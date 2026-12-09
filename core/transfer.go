package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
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
	History string   // event under which Run records the files (HistSyncUp…); "" = upload or download
}

// historyEvent is the event of the files Run copies.
func (o Opts) historyEvent(items []Item) string {
	if o.History != "" {
		return o.History
	}
	for _, it := range items {
		switch it.Action {
		case "upload":
			return HistUpload
		case "download":
			return HistDownload
		}
	}
	return HistDelete
}

func (o Opts) policy() Policy {
	if o.Policy == "" {
		return PolicyOverwrite
	}
	return o.Policy
}

// DefaultSyncExcludes are skipped by folder sync unless the user changes them.
var DefaultSyncExcludes = []string{".DS_Store", ".git", ".svn", "node_modules", "Thumbs.db", "*.ftport-part", ".*.ftport-*", ".*.ftport.part"}

func excluded(name string, pats []string) bool {
	// FTPort's own temporary copies are always skipped, whatever the user
	// chose to exclude
	if name == ".DS_Store" || strings.HasSuffix(name, ".ftport-part") || isSideName(name) {
		return true
	}
	for _, p := range pats {
		if ok, _ := filepath.Match(p, name); ok {
			return true
		}
	}
	return false
}

// junk are files that every sync skips but that are worth nothing: a folder
// deleted by a sync goes with them.
func junk(name string) bool {
	return name == ".DS_Store" || name == "Thumbs.db" || strings.HasSuffix(name, ".ftport-part") || isSideName(name)
}

// trashLocal removes a local file or folder during a sync; tests replace it.
var trashLocal = MoveToTrash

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
	r    io.Reader
	c    counter
	size int64 // bytes expected, 0 if unknown
}

// Size lets the SFTP client see how much is coming: with it, it sends many
// write requests at once instead of waiting for each 32 KB packet's reply.
func (r countingReader) Size() int64 { return r.size }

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

// caseTwin finds in a listing the entry that is p under another name: the
// same name in another Unicode form ("café" decomposed on the Mac, composed
// on the server), or under another case ("Logo.png" for "logo.png") when the
// server confirms with Stat that it does not tell them apart (IIS, SFTP on a
// case-insensitive disk). Elsewhere they are two files and there is none.
func caseTwin(c Client, p string, list map[string]Entry) (Entry, bool) {
	base := path.Base(p)
	k := foldName(base)
	var twin Entry
	n := 0
	for name, e := range list {
		if norm.NFC.String(name) == norm.NFC.String(base) {
			return e, true
		}
		if foldName(name) == k {
			twin = e
			n++
		}
	}
	if n != 1 {
		return Entry{}, false
	}
	if _, err := c.Stat(p); err != nil {
		return Entry{}, false
	}
	return twin, true
}

// unlisted finds a hidden file that the listing of its folder does not show:
// some FTP servers leave dotfiles out of LIST and refuse LIST -a. Taken as
// new, an existing .htaccess would be replaced even with "skip existing" and
// lose its permissions. Stat asks for it by name, only when the listing
// shows no dotfile at all (a server that lists them has none by that name).
func unlisted(c Client, p string, list map[string]Entry) (Entry, bool, error) {
	if !strings.HasPrefix(path.Base(p), ".") {
		return Entry{}, false, nil
	}
	for name := range list {
		if strings.HasPrefix(name, ".") {
			return Entry{}, false, nil
		}
	}
	e, err := c.Stat(p)
	if err == nil {
		return e, true, nil
	}
	if errors.Is(err, ErrNotFound) {
		return Entry{}, false, nil
	}
	return Entry{}, false, err
}

// lookup finds p in the listing of its folder. A folder that cannot be
// listed is an error, not an empty folder: taken as empty, every file in it
// would look new and be replaced even with "skip existing", losing its
// permissions too. Only a folder that does not exist is empty.
func (d *dirCache) lookup(p string) (Entry, bool, error) {
	dir := path.Dir(p)
	items, ok := d.m[dir]
	if !ok {
		items = map[string]Entry{}
		list, err := listOrMissing(d.c, dir)
		if err != nil {
			return Entry{}, false, err
		}
		for _, e := range list {
			items[e.Name] = e
		}
		d.m[dir] = items
	}
	e, ok := items[path.Base(p)]
	if !ok {
		// on a server that ignores case, "Logo.PNG" is the existing
		// "logo.png": taken as new, it would be overwritten even with
		// "skip existing"
		e, ok = caseTwin(d.c, p, items)
	}
	if !ok {
		return unlisted(d.c, p, items)
	}
	return e, ok, nil
}

// listOrMissing lists dir, returning no entries if dir does not exist and the
// error of the listing for any other failure (a dropped connection, a data
// connection the server refused).
func listOrMissing(c Client, dir string) ([]Entry, error) {
	list, err := c.List(dir)
	if err == nil {
		return list, nil
	}
	if _, serr := c.Stat(dir); errors.Is(serr, ErrNotFound) {
		return nil, nil
	}
	return nil, fmt.Errorf("%s: %w", dir, err)
}

func (d *dirCache) forget(p string) { delete(d.m, path.Dir(p)) }

// StoreFile uploads r to remote. With atomic, the data goes to a temporary
// name first and is renamed over the target only when complete, so a site
// never serves a half-written file. The renamed copy is a new file, so an
// existing file's permissions are copied onto it first; when they cannot be
// read or set (FTP servers without UNIX.mode/STAT or SITE CHMOD) or the
// target is a link, the file is overwritten in place instead.
func StoreFile(c Client, remote string, r io.Reader, atomic bool, existing *Entry) error {
	if g, ok := c.(*guarded); ok && g.site().ReadOnly {
		return ErrReadOnly // before keepableMode, which may send SITE CHMOD
	}
	if existing != nil && existing.IsDir {
		// a file never takes the place of a folder (or of a link to one)
		return fmt.Errorf("%s: %w", remote, ErrIsDir)
	}
	if !atomic {
		return c.Store(remote, r)
	}
	var mode uint32
	if existing != nil {
		m, ok := keepableMode(c, remote, existing)
		if !ok {
			return c.Store(remote, r)
		}
		mode = m
	}
	// the temporary file is ours: clean it up even on no-delete sites
	cleanup := func(tmp string) { unwrap(c).Remove(tmp) }
	tmp := sideName(remote, "part")
	if err := c.Store(tmp, r); err != nil {
		cleanup(tmp)
		return err
	}
	if existing != nil {
		if err := c.Chmod(tmp, mode); err != nil {
			cleanup(tmp)
			return fmt.Errorf("permessi del file caricato: %w", err)
		}
	}
	if err := c.Replace(tmp, remote); err != nil {
		cleanup(tmp)
		return err
	}
	return nil
}

// modeKeeper is implemented by clients that do not list permissions but can
// read and set them per file (FTP).
type modeKeeper interface {
	ModeOf(p string) (uint32, bool)
	CanChmod(p string, mode uint32) bool
}

// keepableMode returns the permissions to give the replacement of existing,
// and false if they cannot be carried over.
func keepableMode(c Client, p string, existing *Entry) (uint32, bool) {
	if existing.IsLink {
		return 0, false // replacing would turn the link into a plain file
	}
	if existing.Mode != "" { // SFTP: listed
		m, ok := parseMode(existing.Mode)
		// setting the file's own mode again tells whether chmod works: some
		// servers refuse it (SETSTAT denied), and the upload of the
		// temporary copy would then fail instead of overwriting in place
		if !ok || unwrap(c).Chmod(p, m) != nil {
			return 0, false
		}
		return m, true
	}
	mk, ok := unwrap(c).(modeKeeper)
	if !ok {
		return 0, false
	}
	m, ok := mk.ModeOf(p)
	if !ok || !mk.CanChmod(p, m) {
		return 0, false
	}
	return m, true
}

// parseMode turns an ls-style mode such as "-rwxr-sr-x" into 02755.
func parseMode(s string) (uint32, bool) {
	if len(s) != 10 || !strings.ContainsRune("-dlbcps", rune(s[0])) {
		return 0, false
	}
	special := [9]uint32{2: 0o4000, 5: 0o2000, 8: 0o1000}
	var m uint32
	for i, ch := range s[1:] {
		bit := uint32(1) << uint(8-i)
		switch {
		case ch == '-':
		case ch == rune("rwxrwxrwx"[i]):
			m |= bit
		case (i == 2 || i == 5) && ch == 's', i == 8 && ch == 't':
			m |= bit | special[i]
		case (i == 2 || i == 5) && ch == 'S', i == 8 && ch == 'T':
			m |= special[i]
		default:
			return 0, false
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
	// renameFrom is the local copy under another case ("Logo.PNG" for
	// "logo.png" on a case-insensitive Mac volume): renamed before the
	// download, which would otherwise keep the old name
	renameFrom string
}

// Run executes items in order. What it uploads, downloads and deletes on
// the server is recorded in the site's history as one commit; local copies
// of the site's files that downloads replace, as one commit before it.
func Run(ctx context.Context, c Client, items []Item, opts Opts, prog Progress) error {
	hist := historyBatchFor(c, opts.historyEvent(items))
	replaced := historyBatchFor(c, HistLocal)
	defer func() {
		replaced.Commit()
		hist.Commit()
	}()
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
			if it.renameFrom != "" {
				os.Rename(it.renameFrom, it.Local) // best effort: only the case changes
			}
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
			var size int64
			if st, serr := in.Stat(); serr == nil {
				size = st.Size()
			}
			cp := hist.Capture(it.Remote, size)
			var r io.Reader = in
			if cp != nil {
				r = io.TeeReader(in, cp) // the bytes sent, not the file as it is later
			}
			err = StoreFile(c, it.Remote, countingReader{r, counter{ctx, &done, tick}, size}, opts.Atomic, it.exists)
			in.Close()
			if err == nil {
				hist.PutCaptured(it.Remote, cp)
				if !it.Mod.IsZero() {
					c.SetModTime(it.Remote, it.Mod) // best effort: keeps "changed" comparisons exact
				}
			}
			fileIdx++
		case "download":
			if err = os.MkdirAll(filepath.Dir(it.Local), 0o755); err != nil {
				break
			}
			if it.renameFrom != "" {
				os.Rename(it.renameFrom, it.Local) // best effort: only the case changes
			}
			// a temporary name of its own: two downloads of files with the
			// same name into one folder (production and staging) must not
			// write into the same file
			tmp := filepath.Join(filepath.Dir(it.Local), sideBase(filepath.Base(it.Local), "part"))
			var out *os.File
			out, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
			if err != nil {
				break
			}
			if st, serr := os.Stat(it.Local); serr == nil && st.Mode().IsRegular() {
				out.Chmod(st.Mode().Perm()) // a script replaced by a download stays executable
			}
			cp := hist.Capture(it.Remote, it.Size)
			var w io.Writer = out
			if cp != nil {
				w = io.MultiWriter(out, cp)
			}
			err = c.Retrieve(it.Remote, countingWriter{w, counter{ctx, &done, tick}})
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				os.Remove(tmp)
				break
			}
			if cp != nil && !cp.over {
				replaced.keepReplaced(it.Remote, it.Local, cp.buf.Bytes())
			}
			if err = os.Rename(tmp, it.Local); err == nil {
				hist.PutCaptured(it.Remote, cp)
				if !it.Mod.IsZero() {
					os.Chtimes(it.Local, it.Mod, it.Mod)
				}
			} else {
				os.Remove(tmp) // a folder in the way: no hidden copy left behind
			}
			fileIdx++
		case "delete-remote":
			if err = removeAll(c, it.Remote); err == nil {
				hist.Delete(it.Remote)
			}
		case "delete-local":
			err = trashLocal(it.Local) // recoverable from the Trash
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
	if e, err := c.Stat(remote); err == nil && e.IsDir {
		remote = path.Join(remote, filepath.Base(local))
	}
	return planUploadTo(c, local, remote, opts)
}

// planUploadTo lists what uploading local as target (its full remote path)
// does.
func planUploadTo(c Client, local, remote string, opts Opts) ([]Item, error) {
	st, err := os.Stat(local)
	if err != nil {
		return nil, err
	}
	dc := newDirCache(c)
	exact := ExactTimes(c)
	var items []Item
	add := func(lp, rp, rel string, fi os.FileInfo) error {
		ex, ok, err := dc.lookup(rp)
		if err != nil {
			return err
		}
		if ok && ex.IsDir {
			return fmt.Errorf("%s: %w", rp, ErrIsDir)
		}
		if ok && ex.IsLink { // compare the file it points to, not the link's length
			if st, err := c.Stat(rp); err == nil {
				ex.Size, ex.ModTime = st.Size, st.ModTime
			}
		}
		do, why := needsTransfer(opts.policy(), fi.Size(), fi.ModTime(), ok, ex.Size, ex.ModTime, exact)
		if !do {
			return nil
		}
		it := Item{Action: "upload", Rel: rel, Local: lp, Remote: rp, Size: fi.Size(), Mod: fi.ModTime(), Reason: why}
		if ok {
			e := ex
			it.exists = &e
			if ex.Path != "" && path.Dir(ex.Path) == path.Dir(rp) {
				it.Remote = ex.Path // the name the server already uses for it
			}
		}
		items = append(items, it)
		return nil
	}
	if !st.IsDir() {
		if err := add(local, remote, filepath.Base(local), st); err != nil {
			return nil, err
		}
		return items, nil
	}
	if e, ok, err := dc.lookup(remote); err != nil {
		return nil, err
	} else if ok && e.IsDir && e.Path != "" && path.Dir(e.Path) == path.Dir(remote) {
		remote = e.Path // the server's name for the same folder
	}
	items = append(items, Item{Action: "mkdir-remote", Remote: remote, Rel: filepath.Base(local)})
	root := local // Walk does not enter a root that is a symlink: walk its target
	if r, err := filepath.EvalSymlinks(local); err == nil {
		root = r
	}
	remoteDirs := map[string]string{} // local rel folder → its remote path
	err = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if p != root && excluded(fi.Name(), opts.Exclude) {
			if fi.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		// inside a folder the server has under another name (the same name
		// in another Unicode form), go on with the server's name
		rp := path.Join(remote, filepath.ToSlash(rel))
		if parent, ok := remoteDirs[filepath.Dir(rel)]; ok {
			rp = path.Join(parent, fi.Name())
		}
		if fi.IsDir() {
			if p != root {
				if e, ok, err := dc.lookup(rp); err != nil {
					return err
				} else if !ok {
					items = append(items, Item{Action: "mkdir-remote", Remote: rp, Rel: rel})
				} else if e.Path != "" && path.Dir(e.Path) == path.Dir(rp) {
					rp = e.Path
				}
			}
			remoteDirs[rel] = rp
		} else if fi.Mode().IsRegular() {
			return add(p, rp, rel, fi)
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
	// on a Mac volume that ignores case, README.txt and readme.txt from the
	// server would be written into one file, the second over the first
	ci := caseInsensitive(existingAncestor(local))
	var walk func(r, l, rel string) error
	walk = func(r, l, rel string) error {
		list, err := c.List(r)
		if err != nil {
			return err
		}
		seen := map[string]string{}
		for _, it := range list {
			if excluded(it.Name, opts.Exclude) {
				continue
			}
			if ci {
				k := foldName(it.Name)
				if other, ok := seen[k]; ok {
					return fmt.Errorf("%s e %s sul server diventerebbero lo stesso file su questo Mac, che non distingue maiuscole e minuscole", path.Join(r, other), it.Path)
				}
				seen[k] = it.Name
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
				if it.IsLink { // compare the file it points to, not the link's length
					if st, err := c.Stat(it.Path); err == nil {
						it.Size, it.ModTime = st.Size, st.ModTime
					}
				}
				add(it, lp, rr)
			}
		}
		return nil
	}
	return items, walk(e.Path, local, e.Name)
}

// UploadInto copies a local file or folder inside the remote folder dir,
// creating it if needed. Upload alone would take a missing dir (renamed or
// deleted while the job waited in the queue) as the name of the copy: every
// file queued for that folder would become one file called like the folder.
func UploadInto(ctx context.Context, c Client, local, dir string, opts Opts, prog Progress) error {
	if err := MkdirAll(c, dir); err != nil {
		return err
	}
	items, err := planUploadTo(c, local, path.Join(dir, filepath.Base(local)), opts)
	if err != nil {
		return err
	}
	return Run(ctx, c, items, opts, prog)
}

// Download copies a remote file or folder to local.
func Download(ctx context.Context, c Client, remote, local string, opts Opts, prog Progress) error {
	items, err := PlanDownload(c, remote, local, opts)
	if err != nil {
		return err
	}
	return Run(ctx, c, items, opts, prog)
}

// DownloadInto copies a remote file or folder inside the local folder dir,
// creating it if needed. Download alone would take a missing dir as the name
// of the copy: every file queued for that folder would be written to one
// file called like the folder, each over the previous one.
func DownloadInto(ctx context.Context, c Client, remote, dir string, opts Opts, prog Progress) error {
	dir = ExpandHome(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return Download(ctx, c, remote, dir, opts, prog)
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
// A listing that fails is an error: reporting "no conflicts" would let the
// upload replace existing files without asking.
func UploadConflicts(c Client, locals []string, remoteDir string) ([]string, error) {
	out := []string{}
	list, err := listOrMissing(c, remoteDir)
	if err != nil {
		return nil, err
	}
	names := map[string]Entry{}
	for _, e := range list {
		names[e.Name] = e
	}
	for _, l := range locals {
		b := filepath.Base(l)
		if _, ok := names[b]; ok {
			out = append(out, b)
		} else if _, ok := caseTwin(c, path.Join(remoteDir, b), names); ok {
			out = append(out, b)
		} else if _, ok, err := unlisted(c, path.Join(remoteDir, b), names); err != nil {
			return nil, err
		} else if ok {
			out = append(out, b)
		}
	}
	return out, nil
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
