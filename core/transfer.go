package core

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Progress receives byte and file counters during a transfer.
type Progress func(doneBytes, totalBytes int64, doneFiles, totalFiles int, current string)

// Policy decides what happens when the destination file already exists.
type Policy string

const (
	PolicyOverwrite Policy = "overwrite" // always replace
	PolicySkip      Policy = "skip"      // keep the existing file
	PolicyChanged   Policy = "changed"   // replace only if size or date differ
)

type Opts struct {
	Policy  Policy
	Atomic  bool     // upload to a temp name, then rename over the target
	Exclude []string // name patterns skipped while walking folders
}

func (o Opts) policy() Policy {
	if o.Policy == "" {
		return PolicyOverwrite
	}
	return o.Policy
}

// DefaultSyncExcludes are skipped by folder sync unless the user changes them.
var DefaultSyncExcludes = []string{".DS_Store", ".git", ".svn", "node_modules", "Thumbs.db", "*.ftport-part", ".*.ftport.part"}

func excluded(name string, pats []string) bool {
	if name == ".DS_Store" || strings.HasSuffix(name, ".ftport-part") || strings.HasSuffix(name, ".ftport.part") {
		return true
	}
	for _, p := range pats {
		if ok, _ := filepath.Match(p, name); ok {
			return true
		}
	}
	return false
}

// ---------------- counting I/O ----------------

type counter struct {
	ctx  context.Context
	n    *int64
	tick func()
}

func (c counter) add(k int) error {
	*c.n += int64(k)
	if c.tick != nil {
		c.tick()
	}
	return c.ctx.Err()
}

type countingReader struct {
	r io.Reader
	c counter
}

func (r countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if cerr := r.c.add(n); cerr != nil {
		return n, cerr
	}
	return n, err
}

type countingWriter struct {
	w io.Writer
	c counter
}

func (w countingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if cerr := w.c.add(n); cerr != nil {
		return n, cerr
	}
	return n, err
}

// ---------------- remote directory cache ----------------

type dirCache struct {
	c Client
	m map[string]map[string]Entry
}

func newDirCache(c Client) *dirCache { return &dirCache{c: c, m: map[string]map[string]Entry{}} }

func (d *dirCache) lookup(p string) (Entry, bool) {
	dir := path.Dir(p)
	items, ok := d.m[dir]
	if !ok {
		items = map[string]Entry{}
		if list, err := d.c.List(dir); err == nil {
			for _, e := range list {
				items[e.Name] = e
			}
		}
		d.m[dir] = items
	}
	e, ok := items[path.Base(p)]
	return e, ok
}

func (d *dirCache) forget(p string) { delete(d.m, path.Dir(p)) }

func protocolOf(c Client) Protocol {
	if g, ok := c.(*guarded); ok {
		return g.site.Protocol
	}
	if _, ok := c.(*sftpClient); ok {
		return ProtoSFTP
	}
	return ProtoFTP
}

// StoreFile uploads r to remote. With atomic, the data goes to a temporary
// name first and is renamed over the target only when complete, so a site
// never serves a half-written file. Over FTP an existing file is overwritten
// in place instead, because a renamed copy would lose its permissions.
func StoreFile(c Client, remote string, r io.Reader, atomic bool, existing *Entry) error {
	isSFTP := protocolOf(c) == ProtoSFTP
	if !atomic || (existing != nil && !isSFTP) {
		return c.Store(remote, r)
	}
	tmp := path.Join(path.Dir(remote), "."+path.Base(remote)+"."+NewID()[:6]+".ftport.part")
	if err := c.Store(tmp, r); err != nil {
		c.Remove(tmp)
		return err
	}
	if existing != nil && isSFTP && existing.Mode != "" {
		if m, ok := parseMode(existing.Mode); ok {
			c.Chmod(tmp, m)
		}
	}
	if err := c.Replace(tmp, remote); err != nil {
		c.Remove(tmp)
		return err
	}
	return nil
}

func parseMode(s string) (uint32, bool) {
	// "-rw-r--r--" → 0644
	if len(s) != 10 {
		return 0, false
	}
	var m uint32
	for i, ch := range s[1:] {
		if ch != '-' {
			m |= 1 << uint(8-i)
		}
	}
	return m, true
}

// needsTransfer decides whether a source file has to be copied over the
// destination. dstExact says whether the destination's modification time is
// trustworthy: false for FTP servers that list times without seconds (no
// MLSD) or cannot set them after an upload (no MFMT). There an uploaded file
// carries the upload time, so only a source newer than the destination counts
// as a change; comparing for equality would re-upload everything every time.
func needsTransfer(p Policy, srcSize int64, srcMod time.Time, exists bool, dstSize int64, dstMod time.Time, dstExact bool) (bool, string) {
	if !exists {
		return true, "nuovo"
	}
	switch p {
	case PolicySkip:
		return false, "esiste già"
	case PolicyChanged:
		if srcSize != dstSize {
			return true, "dimensione diversa"
		}
		if srcMod.IsZero() || dstMod.IsZero() {
			return false, "uguale"
		}
		d := srcMod.Sub(dstMod)
		if !dstExact {
			if d > 2*time.Second {
				return true, "più recente"
			}
			return false, "uguale"
		}
		if d < 0 {
			d = -d
		}
		if d > 2*time.Second {
			return true, "data diversa"
		}
		return false, "uguale"
	}
	return true, "sovrascritto"
}

// ---------------- plan + execution ----------------

// Item is one step of a transfer or sync.
type Item struct {
	Action string    `json:"action"` // upload | download | mkdir-remote | mkdir-local | delete-remote | delete-local
	Rel    string    `json:"rel"`
	Local  string    `json:"local"`
	Remote string    `json:"remote"`
	Size   int64     `json:"size"`
	Mod    time.Time `json:"-"`
	Reason string    `json:"reason,omitempty"`
	exists *Entry
}

// Run executes items in order.
func Run(ctx context.Context, c Client, items []Item, opts Opts, prog Progress) error {
	var total int64
	nfiles := 0
	for _, it := range items {
		if it.Action == "upload" || it.Action == "download" {
			total += it.Size
			nfiles++
		}
	}
	var done int64
	fileIdx := 0
	made := map[string]bool{}
	ensureRemote := func(d string) error {
		if made[d] {
			return nil
		}
		if err := MkdirAll(c, d); err != nil {
			return err
		}
		made[d] = true
		return nil
	}
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		cur := it.Rel
		tick := func() {
			if prog != nil {
				prog(done, total, fileIdx, nfiles, cur)
			}
		}
		var err error
		switch it.Action {
		case "mkdir-remote":
			err = ensureRemote(it.Remote)
		case "mkdir-local":
			err = os.MkdirAll(it.Local, 0o755)
		case "upload":
			if err = ensureRemote(path.Dir(it.Remote)); err != nil {
				break
			}
			var in *os.File
			in, err = os.Open(it.Local)
			if err != nil {
				break
			}
			err = StoreFile(c, it.Remote, countingReader{in, counter{ctx, &done, tick}}, opts.Atomic, it.exists)
			in.Close()
			if err == nil && !it.Mod.IsZero() {
				c.SetModTime(it.Remote, it.Mod) // best effort: keeps "changed" comparisons exact
			}
			fileIdx++
		case "download":
			if err = os.MkdirAll(filepath.Dir(it.Local), 0o755); err != nil {
				break
			}
			tmp := it.Local + ".ftport-part"
			var out *os.File
			out, err = os.Create(tmp)
			if err != nil {
				break
			}
			err = c.Retrieve(it.Remote, countingWriter{out, counter{ctx, &done, tick}})
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				os.Remove(tmp)
				break
			}
			if err = os.Rename(tmp, it.Local); err == nil && !it.Mod.IsZero() {
				os.Chtimes(it.Local, it.Mod, it.Mod)
			}
			fileIdx++
		case "delete-remote":
			err = RemoveAll(c, it.Remote)
		case "delete-local":
			err = os.RemoveAll(it.Local)
		}
		if err != nil {
			where := it.Remote
			if strings.HasSuffix(it.Action, "local") || it.Action == "download" {
				where = it.Local
			}
			return fmt.Errorf("%s: %w", where, err)
		}
	}
	if prog != nil {
		prog(done, total, nfiles, nfiles, "")
	}
	return nil
}

// PlanUpload lists what uploading local (file or folder) into remote does.
// If remote is an existing directory the item is placed inside it.
func PlanUpload(c Client, local, remote string, opts Opts) ([]Item, error) {
	st, err := os.Stat(local)
	if err != nil {
		return nil, err
	}
	if e, err := c.Stat(remote); err == nil && e.IsDir {
		remote = path.Join(remote, filepath.Base(local))
	}
	dc := newDirCache(c)
	exact := ExactTimes(c)
	var items []Item
	add := func(lp, rp, rel string, fi os.FileInfo) {
		ex, ok := dc.lookup(rp)
		do, why := needsTransfer(opts.policy(), fi.Size(), fi.ModTime(), ok, ex.Size, ex.ModTime, exact)
		if !do {
			return
		}
		it := Item{Action: "upload", Rel: rel, Local: lp, Remote: rp, Size: fi.Size(), Mod: fi.ModTime(), Reason: why}
		if ok {
			e := ex
			it.exists = &e
		}
		items = append(items, it)
	}
	if !st.IsDir() {
		add(local, remote, filepath.Base(local), st)
		return items, nil
	}
	items = append(items, Item{Action: "mkdir-remote", Remote: remote, Rel: filepath.Base(local)})
	err = filepath.Walk(local, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if p != local && excluded(fi.Name(), opts.Exclude) {
			if fi.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(local, p)
		rp := path.Join(remote, filepath.ToSlash(rel))
		if fi.IsDir() {
			if p != local {
				if _, ok := dc.lookup(rp); !ok {
					items = append(items, Item{Action: "mkdir-remote", Remote: rp, Rel: rel})
				}
			}
		} else if fi.Mode().IsRegular() {
			add(p, rp, rel, fi)
		}
		return nil
	})
	return items, err
}

// PlanDownload lists what downloading remote (file or folder) into local does.
// If local is an existing directory the item is placed inside it.
func PlanDownload(c Client, remote, local string, opts Opts) ([]Item, error) {
	e, err := c.Stat(remote)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(local); err == nil && st.IsDir() {
		local = filepath.Join(local, e.Name)
	}
	var items []Item
	add := func(en Entry, lp, rel string) {
		st, err := os.Stat(lp)
		exists := err == nil
		var sz int64
		var mt time.Time
		if exists {
			sz, mt = st.Size(), st.ModTime()
		}
		do, why := needsTransfer(opts.policy(), en.Size, en.ModTime, exists, sz, mt, true)
		if do {
			items = append(items, Item{Action: "download", Rel: rel, Local: lp, Remote: en.Path, Size: en.Size, Mod: en.ModTime, Reason: why})
		}
	}
	if !e.IsDir {
		add(e, local, e.Name)
		return items, nil
	}
	items = append(items, Item{Action: "mkdir-local", Local: local, Rel: e.Name})
	var walk func(r, l, rel string) error
	walk = func(r, l, rel string) error {
		list, err := c.List(r)
		if err != nil {
			return err
		}
		for _, it := range list {
			if excluded(it.Name, opts.Exclude) {
				continue
			}
			lp := filepath.Join(l, it.Name)
			rr := path.Join(rel, it.Name)
			if it.IsDir {
				if it.IsLink {
					continue
				}
				items = append(items, Item{Action: "mkdir-local", Local: lp, Rel: rr})
				if err := walk(it.Path, lp, rr); err != nil {
					return err
				}
			} else {
				add(it, lp, rr)
			}
		}
		return nil
	}
	return items, walk(e.Path, local, e.Name)
}

// Download copies a remote file or folder to local.
func Download(ctx context.Context, c Client, remote, local string, opts Opts, prog Progress) error {
	items, err := PlanDownload(c, remote, local, opts)
	if err != nil {
		return err
	}
	return Run(ctx, c, items, opts, prog)
}

// Upload copies a local file or folder to remote.
func Upload(ctx context.Context, c Client, local, remote string, opts Opts, prog Progress) error {
	items, err := PlanUpload(c, local, remote, opts)
	if err != nil {
		return err
	}
	return Run(ctx, c, items, opts, prog)
}

// UploadConflicts returns the names of locals that already exist in remoteDir.
func UploadConflicts(c Client, locals []string, remoteDir string) []string {
	out := []string{}
	list, err := c.List(remoteDir)
	if err != nil {
		return out
	}
	names := map[string]bool{}
	for _, e := range list {
		names[e.Name] = true
	}
	for _, l := range locals {
		if names[filepath.Base(l)] {
			out = append(out, filepath.Base(l))
		}
	}
	return out
}

// DownloadConflicts returns the names of remotes that already exist in localDir.
func DownloadConflicts(remotes []string, localDir string) []string {
	out := []string{}
	for _, r := range remotes {
		if _, err := os.Stat(filepath.Join(localDir, path.Base(r))); err == nil {
			out = append(out, path.Base(r))
		}
	}
	return out
}
