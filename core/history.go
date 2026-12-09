package core

// The history keeps, for each site, a git repository with the versions of
// its remote files that FTPort has seen or written: files downloaded,
// uploaded, saved in a remote edit, restored, deleted on the server, and
// local copies about to be replaced by the server's. Paths in the repository
// are the remote paths without the leading "/", so a file has one history
// whatever local folder it was copied to. The repository is bare and lives
// in DataDir()/history/<site id>.git, never in the site's local folder:
// nothing of it can end up on the server with a sync, and a git repository of
// the user's project is left alone. `git --git-dir=<dir> log` reads it.

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/utils/diff"
	"github.com/sergi/go-diff/diffmatchpatch"
)

// History events, saved in each commit as "FTPort-Event: <event>".
const (
	HistEdit     = "edit"      // saved in a remote edit and uploaded
	HistOpen     = "open"      // the server's copy, downloaded to edit it
	HistUpload   = "upload"    // uploaded from the Mac
	HistDownload = "download"  // downloaded to the Mac
	HistSyncUp   = "sync-up"   // uploaded by a sync
	HistSyncDown = "sync-down" // downloaded by a sync
	HistLocal    = "local"     // a local copy about to be replaced by the server's
	HistDelete   = "delete"    // deleted on the server
	HistRename   = "rename"    // renamed on the server
	HistRestore  = "restore"   // an old version uploaded again
	HistWrite    = "write"     // written with `ftport write`
)

var histLabels = map[string]string{
	HistEdit: "Modifica remota", HistOpen: "Versione del server", HistUpload: "Caricato",
	HistDownload: "Scaricato", HistSyncUp: "Sincronizzazione ↑", HistSyncDown: "Sincronizzazione ↓",
	HistLocal: "Copia locale sostituita", HistDelete: "Eliminato dal server", HistRename: "Rinominato",
	HistRestore: "Ripristinato", HistWrite: "Scritto dalla CLI",
}

// HistoryLabel is the Italian name of an event.
func HistoryLabel(event string) string {
	if l, ok := histLabels[event]; ok {
		return l
	}
	return event
}

// DefaultHistoryExcludes are file types left out of the history: media and
// archives are large, do not compress and are rarely edited.
var DefaultHistoryExcludes = []string{
	"*.jpg", "*.jpeg", "*.png", "*.gif", "*.webp", "*.avif", "*.heic", "*.bmp", "*.tif", "*.tiff", "*.ico",
	"*.psd", "*.ai", "*.mp4", "*.mov", "*.m4v", "*.avi", "*.mkv", "*.webm", "*.mp3", "*.wav", "*.ogg",
	"*.flac", "*.m4a", "*.zip", "*.gz", "*.tgz", "*.bz2", "*.xz", "*.7z", "*.rar", "*.tar", "*.dmg",
	"*.iso", "*.pdf", "*.woff", "*.woff2", "*.ttf", "*.otf", "*.eot", "*.log", "error_log",
}

// OnHistoryError is told when a version could not be recorded. Recording is
// never allowed to make a transfer or a save fail.
var OnHistoryError func(error)

func historyFailed(err error) {
	if err != nil && OnHistoryError != nil {
		OnHistoryError(err)
	}
}

func historyRoot() string { return filepath.Join(DataDir(), "history") }

// HistoryDir is the repository of a site's history.
func HistoryDir(siteID string) (string, error) {
	if siteID == "" || filepath.Base(siteID) != siteID || strings.HasPrefix(siteID, ".") {
		return "", fmt.Errorf("id del sito non valido: %q", siteID)
	}
	return filepath.Join(historyRoot(), siteID+".git"), nil
}

// HistoryOn reports whether versions of the site are recorded.
func HistoryOn(s *Site) bool { return s != nil && !s.NoHistory && LoadSettings().History }

// histRel turns a remote path into its path in the repository ("" for "/").
func histRel(remote string) string { return strings.TrimPrefix(path.Clean("/"+remote), "/") }

// keeps reports whether a file with this name and size goes in the history.
func (s Settings) historyKeeps(name string, size int64) bool {
	if size > s.historyMax() || excluded(name, nil) { // before lowercasing: ".DS_Store"
		return false
	}
	name = strings.ToLower(name)
	for _, p := range s.HistoryExclude {
		if ok, _ := filepath.Match(strings.ToLower(strings.TrimSpace(p)), name); ok {
			return false
		}
	}
	return true
}

func (s Settings) historyMax() int64 {
	if s.HistoryMaxMB <= 0 {
		return 1 << 40
	}
	return int64(s.HistoryMaxMB) << 20
}

// ---------------- repository access ----------------

var histLocks sync.Map // dir → *sync.Mutex

// lockHistory serializes changes to a repository: between goroutines with a
// mutex, between the app and the CLI with a file lock.
func lockHistory(dir string) (func(), error) {
	m, _ := histLocks.LoadOrStore(dir, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	f, err := os.OpenFile(filepath.Join(dir, "ftport.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		mu.Unlock()
		return nil, err
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		mu.Unlock()
	}, nil
}

// errNoHistory is returned when a site has no history yet.
var errNoHistory = errors.New("nessuna versione registrata per questo sito")

// openHistory opens the repository of a site, creating it if create is set.
func openHistory(siteID string, create bool) (*git.Repository, string, error) {
	dir, err := HistoryDir(siteID)
	if err != nil {
		return nil, "", err
	}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		r, err := git.PlainOpen(dir)
		return r, dir, err
	}
	if !create {
		return nil, dir, errNoHistory
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, dir, err
	}
	os.Chmod(historyRoot(), 0o700) // the files of every site are in there
	unlock, err := lockHistory(dir)
	if err != nil {
		return nil, dir, err
	}
	defer unlock()
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil { // created meanwhile
		r, err := git.PlainOpen(dir)
		return r, dir, err
	}
	r, err := git.PlainInitWithOptions(dir, &git.PlainInitOptions{Bare: true, InitOptions: git.InitOptions{DefaultBranch: plumbing.Main}})
	return r, dir, err
}

func headCommit(r *git.Repository) (*object.Commit, error) {
	ref, err := r.Reference(plumbing.Main, true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.CommitObject(ref.Hash())
}

func putBlob(s storer.EncodedObjectStorer, data []byte) (plumbing.Hash, error) {
	h := plumbing.ComputeHash(plumbing.BlobObject, data)
	if s.HasEncodedObject(h) == nil {
		return h, nil
	}
	obj := s.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	obj.SetSize(int64(len(data)))
	w, err := obj.Writer()
	if err != nil {
		return h, err
	}
	if _, err := w.Write(data); err != nil {
		return h, err
	}
	if err := w.Close(); err != nil {
		return h, err
	}
	return s.SetEncodedObject(obj)
}

// histEntry is what a path becomes in a commit; nil removes it.
type histEntry struct {
	hash plumbing.Hash
	mode filemode.FileMode
}

// writeTree returns base with the changes applied. Paths in ch are relative
// to base; a nil entry removes the path and everything under it. ok is false
// when the result is empty.
func writeTree(s storer.EncodedObjectStorer, base *object.Tree, ch map[string]*histEntry) (plumbing.Hash, bool, error) {
	entries := map[string]object.TreeEntry{}
	if base != nil {
		for _, e := range base.Entries {
			entries[e.Name] = e
		}
	}
	sub := map[string]map[string]*histEntry{}
	for p, e := range ch {
		name, rest, nested := strings.Cut(p, "/")
		if nested {
			if sub[name] == nil {
				sub[name] = map[string]*histEntry{}
			}
			sub[name][rest] = e
			continue
		}
		if e == nil {
			delete(entries, name)
		} else {
			entries[name] = object.TreeEntry{Name: name, Mode: e.mode, Hash: e.hash}
		}
	}
	for name, m := range sub {
		var child *object.Tree
		if e, ok := entries[name]; ok && e.Mode == filemode.Dir {
			t, err := object.GetTree(s, e.Hash)
			if err != nil {
				return plumbing.ZeroHash, false, err
			}
			child = t
		}
		h, ok, err := writeTree(s, child, m)
		if err != nil {
			return plumbing.ZeroHash, false, err
		}
		if ok {
			entries[name] = object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: h}
		} else {
			delete(entries, name)
		}
	}
	list := make([]object.TreeEntry, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	sort.Sort(object.TreeEntrySorter(list))
	t := &object.Tree{Entries: list}
	obj := s.NewEncodedObject()
	if err := t.Encode(obj); err != nil {
		return plumbing.ZeroHash, false, err
	}
	h, err := s.SetEncodedObject(obj)
	return h, len(list) > 0, err
}

// treeIndex finds entries of a tree by path. It walks the tree objects
// itself: go-git's Tree.FindEntry and Tree.Files refuse paths that would be
// unsafe in a checkout (a ".git" folder, "git~1", control characters as in
// the "Icon\r" files of macOS), which a server can have and writeTree
// stores: their versions would not be found. The folders read are kept, so
// looking up the many files of one commit reads each folder once.
type treeIndex struct {
	s    storer.EncodedObjectStorer
	root *object.Tree
	dirs map[string]map[string]*object.TreeEntry // folder path → entries by name; nil = not a folder
}

func newTreeIndex(s storer.EncodedObjectStorer, root *object.Tree) *treeIndex {
	return &treeIndex{s: s, root: root, dirs: map[string]map[string]*object.TreeEntry{}}
}

// folder returns the entries of the folder at dir ("" for the root).
func (x *treeIndex) folder(dir string) map[string]*object.TreeEntry {
	if m, ok := x.dirs[dir]; ok {
		return m
	}
	t := x.root
	if dir != "" {
		t = nil
		parent, name := path.Split(dir)
		if e := x.folder(strings.TrimSuffix(parent, "/"))[name]; e != nil && e.Mode == filemode.Dir {
			t, _ = object.GetTree(x.s, e.Hash)
		}
	}
	var m map[string]*object.TreeEntry
	if t != nil {
		m = make(map[string]*object.TreeEntry, len(t.Entries))
		for i := range t.Entries {
			m[t.Entries[i].Name] = &t.Entries[i]
		}
	}
	x.dirs[dir] = m
	return m
}

// find returns the entry at rel, or nil.
func (x *treeIndex) find(rel string) *object.TreeEntry {
	if x.root == nil || rel == "" {
		return nil
	}
	dir, name := path.Split(rel)
	return x.folder(strings.TrimSuffix(dir, "/"))[name]
}

// findEntry returns the entry at rel in t, or nil.
func findEntry(s storer.EncodedObjectStorer, t *object.Tree, rel string) *object.TreeEntry {
	if t == nil {
		return nil
	}
	return newTreeIndex(s, t).find(rel)
}

// filesAt lists the files of entry e found at rel: rel itself for a file,
// every file under it for a folder.
func filesAt(s storer.EncodedObjectStorer, e *object.TreeEntry, rel string) ([]string, error) {
	if e.Mode != filemode.Dir {
		return []string{rel}, nil
	}
	t, err := object.GetTree(s, e.Hash)
	if err != nil {
		return nil, err
	}
	var out []string
	for i := range t.Entries {
		sub, err := filesAt(s, &t.Entries[i], rel+"/"+t.Entries[i].Name)
		if err != nil {
			return nil, err
		}
		out = append(out, sub...)
	}
	return out, nil
}

const histFilesInMessage = 500

// msgPath is how the path rel of the repository is written in a commit
// message: "/" + rel, quoted when it has a control character. A line break
// in a name would end its line early (and could fake an "FTPort-Event:"
// line), and the "\r" of "Icon\r" would be dropped by the line scanner.
func msgPath(rel string) string {
	p := "/" + rel
	if strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return strconv.Quote(p)
	}
	return p
}

// unquoteMsgPath reads a path written by msgPath.
func unquoteMsgPath(p string) string {
	if strings.HasPrefix(p, `"`) {
		if u, err := strconv.Unquote(p); err == nil {
			return u
		}
	}
	return p
}

// commitChanges applies the changes that build returns (computed from the
// current tree, under the lock) as one commit. Nothing is committed when the
// tree does not change.
func commitChanges(r *git.Repository, dir, event string, summary func(lines []string) string, build func(base *object.Tree) (map[string]*histEntry, []string, error)) error {
	unlock, err := lockHistory(dir)
	if err != nil {
		return err
	}
	defer unlock()
	head, err := headCommit(r)
	if err != nil {
		return err
	}
	var base *object.Tree
	var parents []plumbing.Hash
	if head != nil {
		if base, err = head.Tree(); err != nil {
			return err
		}
		parents = []plumbing.Hash{head.Hash}
	}
	ch, lines, err := build(base)
	if err != nil || len(ch) == 0 {
		return err
	}
	th, _, err := writeTree(r.Storer, base, ch)
	if err != nil {
		return err
	}
	if head != nil && th == head.TreeHash {
		return nil
	}
	sort.Strings(lines)
	var msg strings.Builder
	msg.WriteString(summary(lines) + "\n\n")
	for i, l := range lines {
		if i == histFilesInMessage {
			fmt.Fprintf(&msg, "+%d\n", len(lines)-i)
			break
		}
		msg.WriteString(l + "\n")
	}
	fmt.Fprintf(&msg, "\nFTPort-Event: %s\n", event)
	sig := object.Signature{Name: "FTPort", Email: "ftport@localhost", When: time.Now()}
	c := &object.Commit{Author: sig, Committer: sig, Message: msg.String(), TreeHash: th, ParentHashes: parents}
	obj := r.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		return err
	}
	ch2, err := r.Storer.SetEncodedObject(obj)
	if err != nil {
		return err
	}
	return r.Storer.SetReference(plumbing.NewHashReference(plumbing.Main, ch2))
}

// ---------------- recording ----------------

// HistoryBatch collects the changes of one operation (a sync, a folder
// download, a save) and records them as one commit. The contents go into the
// repository as they come; Commit makes the commit. A nil batch, returned
// when the history is off, ignores every call.
type HistoryBatch struct {
	site    Site
	event   string
	summary string
	set     Settings
	r       *git.Repository
	dir     string
	order   []string
	changes map[string]*histEntry // remote path → new content, nil = deleted
	err     error
}

// NewHistoryBatch starts recording an operation on site; nil when the
// history is off for it. summary may be empty: it is then made from the
// event and the files.
func NewHistoryBatch(site *Site, event, summary string) *HistoryBatch {
	if site == nil || site.NoHistory {
		return nil
	}
	set := LoadSettings()
	if !set.History {
		return nil
	}
	return &HistoryBatch{site: *site, event: event, summary: summary, set: set, changes: map[string]*histEntry{}}
}

// historyBatchFor is NewHistoryBatch for the site of a connection.
func historyBatchFor(c Client, event string) *HistoryBatch {
	g, ok := c.(*guarded)
	if !ok {
		return nil
	}
	return NewHistoryBatch(g.site(), event, "")
}

// Wants reports whether a file of this size at remote would be recorded.
func (b *HistoryBatch) Wants(remote string, size int64) bool {
	return b != nil && b.err == nil && histRel(remote) != "" && b.set.historyKeeps(path.Base(remote), size)
}

func (b *HistoryBatch) repo() bool {
	if b.r == nil && b.err == nil {
		b.r, b.dir, b.err = openHistory(b.site.ID, true)
	}
	return b.err == nil
}

// Put records data as the content of remote.
func (b *HistoryBatch) Put(remote string, data []byte) {
	if !b.Wants(remote, int64(len(data))) || !b.repo() {
		return
	}
	h, err := putBlob(b.r.Storer, data)
	if err != nil {
		b.err = err
		return
	}
	b.set1(remote, &histEntry{hash: h, mode: filemode.Regular})
}

// Delete records that remote (a file or a folder) was removed.
func (b *HistoryBatch) Delete(remote string) {
	if b == nil || histRel(remote) == "" {
		return
	}
	b.set1(remote, nil)
}

func (b *HistoryBatch) set1(remote string, e *histEntry) {
	rel := histRel(remote)
	if _, ok := b.changes[rel]; !ok {
		b.order = append(b.order, rel)
	}
	b.changes[rel] = e
}

// Len is the number of paths recorded so far.
func (b *HistoryBatch) Len() int {
	if b == nil {
		return 0
	}
	return len(b.changes)
}

// Commit records the collected changes. Errors go to OnHistoryError too.
func (b *HistoryBatch) Commit() error {
	if b == nil || len(b.changes) == 0 && b.err == nil {
		return nil
	}
	err := b.commit()
	if err != nil {
		err = fmt.Errorf("storico di %s: %w", b.site.FullPath(), err)
	}
	historyFailed(err)
	return err
}

func (b *HistoryBatch) commit() error {
	if b.err != nil {
		return b.err
	}
	if !b.repo() {
		return b.err
	}
	summary := func(lines []string) string {
		if b.summary != "" {
			return b.summary
		}
		if len(lines) == 1 {
			return HistoryLabel(b.event) + ": " + lines[0][2:]
		}
		return HistoryLabel(b.event) + fmt.Sprintf(": %d file", len(lines))
	}
	return commitChanges(b.r, b.dir, b.event, summary, func(base *object.Tree) (map[string]*histEntry, []string, error) {
		ch := map[string]*histEntry{}
		var lines []string
		idx := newTreeIndex(b.r.Storer, base)
		for _, rel := range b.order {
			e := b.changes[rel]
			old := idx.find(rel)
			switch {
			case e == nil && old != nil:
				ch[rel] = nil
				files, err := filesAt(b.r.Storer, old, rel)
				if err != nil {
					return nil, nil, err
				}
				for _, f := range files {
					lines = append(lines, "D "+msgPath(f))
				}
			case e == nil:
			case old == nil || old.Mode != e.mode:
				ch[rel] = e
				lines = append(lines, "A "+msgPath(rel))
			case old.Hash != e.hash:
				ch[rel] = e
				lines = append(lines, "M "+msgPath(rel))
			}
		}
		return ch, lines, nil
	})
}

// RecordFile records one file's content as a commit of its own.
func RecordFile(site *Site, event, remote string, data []byte) {
	b := NewHistoryBatch(site, event, "")
	b.Put(remote, data)
	b.Commit()
}

// recordDelete records that remote was removed from the server.
func recordDelete(c Client, remote string) {
	b := historyBatchFor(c, HistDelete)
	b.Delete(remote)
	b.Commit()
}

// RecordRename moves the history of from (a file or a folder) to to, after
// a rename on the server.
func RecordRename(c Client, from, to string) {
	g, ok := c.(*guarded)
	if !ok {
		return
	}
	b := NewHistoryBatch(g.site(), HistRename, "")
	rf, rt := histRel(from), histRel(to)
	if b == nil || rf == "" || rt == "" || rf == rt || !b.repo() {
		return
	}
	summary := func([]string) string { return "Rinominato: " + msgPath(rf) + " → " + msgPath(rt) }
	err := commitChanges(b.r, b.dir, HistRename, summary, func(base *object.Tree) (map[string]*histEntry, []string, error) {
		e := findEntry(b.r.Storer, base, rf)
		if e == nil {
			return nil, nil, nil
		}
		files, err := filesAt(b.r.Storer, e, rf)
		if err != nil {
			return nil, nil, err
		}
		var lines []string
		for _, f := range files {
			lines = append(lines, "D "+msgPath(f), "A "+msgPath(rt+strings.TrimPrefix(f, rf)))
		}
		return map[string]*histEntry{rf: nil, rt: {hash: e.Hash, mode: e.Mode}}, lines, nil
	})
	if err != nil {
		historyFailed(fmt.Errorf("storico di %s: %w", g.site().FullPath(), err))
	}
}

// TrashHistory moves the history of a deleted site to the Trash.
func TrashHistory(siteID string) {
	dir, err := HistoryDir(siteID)
	if err != nil {
		return
	}
	if _, err := os.Stat(dir); err == nil {
		MoveToTrash(dir)
	}
}

// capture keeps a copy of what passes through it, up to max bytes: past
// that the file is too large for the history and the copy is dropped.
type capture struct {
	buf  bytes.Buffer
	max  int64
	over bool
}

func (c *capture) Write(p []byte) (int, error) {
	if !c.over {
		if int64(c.buf.Len()+len(p)) > c.max {
			c.over = true
			c.buf = bytes.Buffer{}
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

// Capture returns a writer that keeps what is written, for Put, or nil when
// a file of this size at remote is not recorded.
func (b *HistoryBatch) Capture(remote string, size int64) *capture {
	if !b.Wants(remote, size) {
		return nil
	}
	return &capture{max: b.set.historyMax()}
}

// PutCaptured records what c kept, unless it overflowed.
func (b *HistoryBatch) PutCaptured(remote string, c *capture) {
	if c != nil && !c.over {
		b.Put(remote, c.buf.Bytes())
	}
}

// keepReplaced records the local file about to be replaced by a download of
// remote, when it is the site's own copy of that file (in its local folder,
// at the place of the remote file) and differs from what is coming: edits
// made on the Mac and never uploaded are not lost.
func (b *HistoryBatch) keepReplaced(remote, local string, incoming []byte) {
	if b == nil {
		return
	}
	mapped, keep := editLocalPath(&b.site, remote)
	if !keep || editKey(filepath.Clean(mapped)) != editKey(filepath.Clean(local)) {
		return
	}
	fi, err := os.Lstat(local)
	if err != nil || !fi.Mode().IsRegular() || !b.Wants(remote, fi.Size()) {
		return
	}
	old, err := os.ReadFile(local)
	if err != nil || bytes.Equal(old, incoming) {
		return
	}
	b.Put(remote, old)
}

// ---------------- reading ----------------

// Version is one state of a file in its history.
type Version struct {
	Rev     string    `json:"rev"`
	Time    time.Time `json:"time"`
	Event   string    `json:"event"`
	Label   string    `json:"label"`
	Summary string    `json:"summary"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	Deleted bool      `json:"deleted,omitempty"`
}

// HistoryCommit is one recorded operation and the files it changed.
type HistoryCommit struct {
	Rev     string        `json:"rev"`
	Time    time.Time     `json:"time"`
	Event   string        `json:"event"`
	Label   string        `json:"label"`
	Summary string        `json:"summary"`
	Files   []HistoryFile `json:"files"`
	More    int           `json:"more,omitempty"` // files changed but not listed
}

type HistoryFile struct {
	Path   string `json:"path"`
	Action string `json:"action"` // added | modified | deleted
}

// parseMessage reads a commit message written by commitChanges.
func parseMessage(msg string) (summary, event string, files []HistoryFile, more int) {
	sc := bufio.NewScanner(strings.NewReader(msg))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	first := true
	for sc.Scan() {
		l := sc.Text()
		switch {
		case first:
			summary, first = l, false
		case strings.HasPrefix(l, "FTPort-Event: "):
			event = strings.TrimPrefix(l, "FTPort-Event: ")
		case len(l) > 2 && l[1] == ' ' && strings.ContainsRune("AMD", rune(l[0])):
			files = append(files, HistoryFile{Path: unquoteMsgPath(l[2:]), Action: map[byte]string{'A': "added", 'M': "modified", 'D': "deleted"}[l[0]]})
		case strings.HasPrefix(l, "+"):
			fmt.Sscanf(l, "+%d", &more)
		}
	}
	return
}

// fileAt returns the blob at rel in commit c, if there is a file there.
func fileAt(s storer.EncodedObjectStorer, c *object.Commit, rel string) (plumbing.Hash, bool) {
	if c == nil {
		return plumbing.ZeroHash, false
	}
	t, err := c.Tree()
	if err != nil {
		return plumbing.ZeroHash, false
	}
	e := findEntry(s, t, rel)
	if e == nil || !e.Mode.IsFile() {
		return plumbing.ZeroHash, false
	}
	return e.Hash, true
}

func firstParent(c *object.Commit) *object.Commit {
	if c.NumParents() == 0 {
		return nil
	}
	p, err := c.Parent(0)
	if err != nil {
		return nil
	}
	return p
}

// HistoryVersions lists the versions of a file, newest first: the commits
// where its content changed, appeared or disappeared.
func HistoryVersions(siteID, remote string, limit int) ([]Version, error) {
	out := []Version{}
	rel := histRel(remote)
	r, _, err := openHistory(siteID, false)
	if errors.Is(err, errNoHistory) || rel == "" {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	cur, err := headCommit(r)
	if err != nil {
		return nil, err
	}
	h, ok := fileAt(r.Storer, cur, rel)
	for cur != nil && (limit <= 0 || len(out) < limit) {
		parent := firstParent(cur)
		ph, pok := fileAt(r.Storer, parent, rel)
		if ok != pok || h != ph {
			summary, event, _, _ := parseMessage(cur.Message)
			v := Version{Rev: cur.Hash.String(), Time: cur.Author.When, Event: event, Label: HistoryLabel(event), Summary: summary, Path: "/" + rel}
			if ok {
				if sz, err := r.Storer.EncodedObjectSize(h); err == nil {
					v.Size = sz
				}
			} else {
				v.Deleted = true
			}
			out = append(out, v)
		}
		cur, h, ok = parent, ph, pok
	}
	return out, nil
}

// HistoryLog lists the latest recorded operations of a site, newest first.
// With under set, only those that touched a path at or below it.
func HistoryLog(siteID, under string, limit int) ([]HistoryCommit, error) {
	out := []HistoryCommit{}
	r, _, err := openHistory(siteID, false)
	if errors.Is(err, errNoHistory) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	cur, err := headCommit(r)
	if err != nil {
		return nil, err
	}
	prefix := "/" + histRel(under)
	in := func(p string) bool {
		return prefix == "/" || p == prefix || strings.HasPrefix(p, prefix+"/")
	}
	for ; cur != nil && (limit <= 0 || len(out) < limit); cur = firstParent(cur) {
		summary, event, files, more := parseMessage(cur.Message)
		kept := files[:0]
		for _, f := range files {
			if in(f.Path) {
				kept = append(kept, f)
			}
		}
		if len(kept) == 0 && more == 0 {
			continue
		}
		if kept == nil {
			kept = []HistoryFile{}
		}
		out = append(out, HistoryCommit{Rev: cur.Hash.String(), Time: cur.Author.When, Event: event, Label: HistoryLabel(event), Summary: summary, Files: kept, More: more})
	}
	return out, nil
}

// resolveRev finds the commit of a revision: a full or abbreviated hash,
// "HEAD", "HEAD~2"… An empty rev is the latest commit.
func resolveRev(r *git.Repository, rev string) (*object.Commit, error) {
	if rev == "" {
		rev = "HEAD"
	}
	h, err := r.ResolveRevision(plumbing.Revision(rev))
	if err != nil {
		return nil, fmt.Errorf("versione %q non trovata", rev)
	}
	return r.CommitObject(*h)
}

func readBlob(r *git.Repository, h plumbing.Hash) ([]byte, error) {
	b, err := r.BlobObject(h)
	if err != nil {
		return nil, err
	}
	rd, err := b.Reader()
	if err != nil {
		return nil, err
	}
	defer rd.Close()
	return io.ReadAll(rd)
}

// HistoryContent returns the content of remote as it was in rev.
func HistoryContent(siteID, rev, remote string) ([]byte, error) {
	r, _, err := openHistory(siteID, false)
	if err != nil {
		return nil, err
	}
	c, err := resolveRev(r, rev)
	if err != nil {
		return nil, err
	}
	h, ok := fileAt(r.Storer, c, histRel(remote))
	if !ok {
		return nil, fmt.Errorf("%s non c'è nella versione %s", remote, c.Hash.String()[:8])
	}
	return readBlob(r, h)
}

// DiffLine is a line of a unified diff: Kind is ' ', '+', '-' or '@' (hunk
// header).
type DiffLine struct {
	Kind string `json:"k"`
	Text string `json:"t"`
}

// HistoryDiffResult compares a version of a file with the version before it.
type HistoryDiffResult struct {
	Path      string     `json:"path"`
	Rev       string     `json:"rev"`
	Prev      string     `json:"prev,omitempty"` // commit of the older content; "" if the file was new
	Binary    bool       `json:"binary,omitempty"`
	Added     int        `json:"added"`
	Removed   int        `json:"removed"`
	Lines     []DiffLine `json:"lines"`
	Truncated bool       `json:"truncated,omitempty"`
}

const maxDiffLines = 5000

// HistoryDiff compares a version of remote with the one before it. The
// version is the one remote had in rev (the latest with an empty rev): the
// newest commit up to rev that changed it. Most commits are about other
// files: compared with its parent, rev itself would show no change.
func HistoryDiff(siteID, remote, rev string) (*HistoryDiffResult, error) {
	r, _, err := openHistory(siteID, false)
	if err != nil {
		return nil, err
	}
	c, err := resolveRev(r, rev)
	if err != nil {
		return nil, err
	}
	rel := histRel(remote)
	top := c.Hash.String()[:8]
	h, ok := fileAt(r.Storer, c, rel)
	for {
		p := firstParent(c)
		ph, pok := fileAt(r.Storer, p, rel)
		if ok != pok || h != ph {
			break // c is where the file appeared, changed or disappeared
		}
		if p == nil {
			return nil, fmt.Errorf("nessuna versione di /%s registrata fino alla versione %s", rel, top)
		}
		c, h, ok = p, ph, pok
	}
	res := &HistoryDiffResult{Path: "/" + rel, Rev: c.Hash.String(), Lines: []DiffLine{}}
	var newData, oldData []byte
	if ok {
		if newData, err = readBlob(r, h); err != nil {
			return nil, err
		}
	}
	if p := firstParent(c); p != nil {
		if h, ok := fileAt(r.Storer, p, rel); ok {
			res.Prev = p.Hash.String()
			if oldData, err = readBlob(r, h); err != nil {
				return nil, err
			}
		}
	}
	if isBinary(newData) || isBinary(oldData) {
		res.Binary = true
		return res, nil
	}
	res.Lines, res.Added, res.Removed = unified(string(oldData), string(newData), 3)
	if len(res.Lines) > maxDiffLines {
		res.Lines, res.Truncated = res.Lines[:maxDiffLines], true
	}
	return res, nil
}

func isBinary(b []byte) bool {
	if len(b) > 8000 {
		b = b[:8000]
	}
	return bytes.IndexByte(b, 0) >= 0
}

// Text renders the diff in the unified format.
func (d *HistoryDiffResult) Text() string {
	if d.Binary {
		return "file binario: differenze non mostrate\n"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a%s\n+++ b%s\n", d.Path, d.Path)
	for _, l := range d.Lines {
		if l.Kind == "@" {
			sb.WriteString(l.Text + "\n")
		} else {
			sb.WriteString(l.Kind + l.Text + "\n")
		}
	}
	return sb.String()
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// unified builds the hunks of a line diff from a to b with ctx lines of
// context around each change.
func unified(a, b string, ctx int) (lines []DiffLine, added, removed int) {
	type op struct {
		k string
		t string
	}
	var ops []op
	for _, d := range diff.Do(a, b) {
		k := " "
		switch d.Type {
		case diffmatchpatch.DiffInsert:
			k = "+"
		case diffmatchpatch.DiffDelete:
			k = "-"
		}
		for _, l := range splitLines(d.Text) {
			ops = append(ops, op{k, l})
			switch k {
			case "+":
				added++
			case "-":
				removed++
			}
		}
	}
	show := make([]bool, len(ops))
	for i, o := range ops {
		if o.k == " " {
			continue
		}
		for j := max(0, i-ctx); j <= min(len(ops)-1, i+ctx); j++ {
			show[j] = true
		}
	}
	lines = []DiffLine{}
	oldLn, newLn := 1, 1
	step := func(o op) {
		if o.k != "+" {
			oldLn++
		}
		if o.k != "-" {
			newLn++
		}
	}
	for i := 0; i < len(ops); {
		if !show[i] {
			step(ops[i])
			i++
			continue
		}
		j := i
		oc, nc := 0, 0
		for ; j < len(ops) && show[j]; j++ {
			if ops[j].k != "+" {
				oc++
			}
			if ops[j].k != "-" {
				nc++
			}
		}
		lines = append(lines, DiffLine{Kind: "@", Text: fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldLn, oc, newLn, nc)})
		for ; i < j; i++ {
			lines = append(lines, DiffLine{Kind: ops[i].k, Text: ops[i].t})
			step(ops[i])
		}
	}
	return lines, added, removed
}

// ---------------- restoring ----------------

// HistoryRestore uploads the content remote had in rev back to the server
// and records it as a new version.
func HistoryRestore(c Client, site *Site, remote, rev string) error {
	data, err := HistoryContent(site.ID, rev, remote)
	if err != nil {
		return err
	}
	if err := MkdirAll(c, path.Dir(remote)); err != nil {
		return err
	}
	existing, err := Existing(c, remote)
	if err != nil {
		return err
	}
	if err := StoreFile(c, remote, bytes.NewReader(data), LoadSettings().AtomicUploads, existing); err != nil {
		return err
	}
	short := rev
	if len(short) > 8 {
		short = short[:8]
	}
	b := NewHistoryBatch(site, HistRestore, "Ripristinato: "+msgPath(histRel(remote))+" (versione "+short+")")
	b.Put(remote, data)
	b.Commit()
	return nil
}

// HistorySnapshot writes the content of remote in rev to a read-only file in
// the cache and returns its path, to open it.
func HistorySnapshot(siteID, remote, rev string) (string, error) {
	r, _, err := openHistory(siteID, false)
	if err != nil {
		return "", err
	}
	c, err := resolveRev(r, rev)
	if err != nil {
		return "", err
	}
	rel := histRel(remote)
	h, ok := fileAt(r.Storer, c, rel)
	if !ok {
		return "", fmt.Errorf("%s non c'è nella versione %s", remote, c.Hash.String()[:8])
	}
	data, err := readBlob(r, h)
	if err != nil {
		return "", err
	}
	// one folder per commit (not per rev: "HEAD" moves) and the file at its
	// remote path inside it: two files with the same name in different
	// folders are two different copies
	p := filepath.Join(os.Getenv("HOME"), "Library", "Caches", "FTPort", "history", siteID, c.Hash.String()[:12], filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	os.Chmod(p, 0o600) // an earlier copy is read-only
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return "", err
	}
	os.Chmod(p, 0o400)
	return p, nil
}
