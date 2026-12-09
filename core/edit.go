package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/text/unicode/norm"
)

// EditSession is a remote file opened in a local editor; every save is
// uploaded back automatically.
type EditSession struct {
	ID         string    `json:"id"`
	SiteID     string    `json:"siteId"`
	SiteName   string    `json:"siteName"`
	Remote     string    `json:"remote"`
	Local      string    `json:"local"`
	Opened     time.Time `json:"opened"`
	LastUpload time.Time `json:"lastUpload,omitempty"`
	Uploads    int       `json:"uploads"`
	State      string    `json:"state"`          // watching | uploading | error
	Keep       bool      `json:"keep,omitempty"` // local copy lives in the site's local folder and is not deleted on close
	Error      string    `json:"error,omitempty"`

	hash   [32]byte // content the server has, as far as this session knows
	server string   // ServerOf the site when the file was opened
	timer  *time.Timer
	busy   bool // an upload is running
	dirty  bool // the file was saved again while uploading
}

// Open modes, for when the local copy differs from the server's.
const (
	EditAsk    = ""       // fail with LocalDiffersError
	EditServer = "server" // replace the local copy with the server's
	EditLocal  = "local"  // keep the local copy: it is uploaded at the next save
)

// LocalDiff describes a local copy that differs from the file on the server.
type LocalDiff struct {
	Local      string    `json:"local"`
	Remote     string    `json:"remote"`
	LocalSize  int64     `json:"localSize"`
	LocalMod   time.Time `json:"localMod"`
	RemoteSize int64     `json:"remoteSize"`
	RemoteMod  time.Time `json:"remoteMod"`
}

// LocalDiffersError stops Open from overwriting local work: the local copy
// exists, differs from the server and was not uploaded by this session.
type LocalDiffersError struct{ Info LocalDiff }

func (e *LocalDiffersError) Error() string {
	b, _ := json.Marshal(e.Info)
	return "LOCAL_DIFFERS:" + string(b)
}

type Editor struct {
	mu       sync.Mutex
	sessions map[string]*EditSession // by editKey of the local path
	// orphans are closed sessions whose upload is still running, by key:
	// reopening the file must not take the server's copy, which that upload
	// is about to replace, nor upload a newer save before it lands
	orphans  map[string]*EditSession
	watcher  *fsnotify.Watcher
	dirs     map[string]int
	conns    map[string]*editConn // by site id
	OnChange func(EditSession)
	Password func(siteID string) string
	App      func() string                                  // editor app name; "" = macOS default
	Launch   func(local string) error                       // overrides how the file is opened (tests)
	FindSite func(id string) (*Site, error)                 // overrides the site lookup (tests)
	Dial     func(s *Site, password string) (Client, error) // overrides Connect (tests)
}

// editConn is a connection kept open between saves, so an upload does not
// pay for a new login. It is closed after editIdle without use.
type editConn struct {
	c    Client
	refs int
	dead bool
	idle *time.Timer
}

const editIdle = 60 * time.Second

func NewEditor() (*Editor, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	e := &Editor{sessions: map[string]*EditSession{}, orphans: map[string]*EditSession{}, watcher: w, dirs: map[string]int{}, conns: map[string]*editConn{}}
	go e.loop()
	return e, nil
}

func editCacheDir() string {
	return filepath.Join(os.Getenv("HOME"), "Library", "Caches", "FTPort", "edit")
}

// editLocalPath says where the local copy of remote goes. With a local folder
// set on the site the copy mirrors the remote tree there (relative to the
// site's remote path) and is kept; otherwise it goes to the cache.
func editLocalPath(site *Site, remote string) (string, bool) {
	// cleaned as an absolute path: "../" in a typed relative path must not
	// lead out of the cache (a copy there is deleted on close)
	r := path.Clean("/" + remote)
	cache := filepath.Join(editCacheDir(), site.ID, filepath.FromSlash(r))
	local := ExpandHome(site.LocalPath)
	if local == "" || !filepath.IsAbs(local) {
		return cache, false
	}
	if base := path.Clean("/" + site.RemotePath); base != "/" {
		if r == base || !strings.HasPrefix(r, base+"/") {
			return cache, false // outside the mapped tree
		}
		r = strings.TrimPrefix(r, base)
	}
	return filepath.Join(local, filepath.FromSlash(strings.TrimPrefix(r, "/"))), true
}

// editKey is the key of a local copy in Editor.sessions. On a
// case-insensitive Mac volume "Config.php" and "config.php" are one file, and
// the watcher reports it with the case it has on disk: the key folds case
// (and Unicode normalization) so the save finds its session, and two remote
// files differing only in case cannot share a copy unnoticed.
func editKey(local string) string {
	if caseInsensitive(existingAncestor(filepath.Dir(local))) {
		return strings.ToLower(norm.NFC.String(local))
	}
	return local
}

// riskyExt lists extensions that macOS would run, install or act on when
// opened with their default app (Terminal, Python Launcher, Java, Installer,
// System Settings…). A remote file is someone else's content: these are
// opened as text.
var riskyExt = map[string]bool{
	".command": true, ".tool": true, ".terminal": true, ".sh": true, ".bash": true, ".zsh": true, ".csh": true,
	".ksh": true, ".py": true, ".pyw": true, ".pyc": true, ".pl": true, ".rb": true, ".jar": true, ".jnlp": true,
	".app": true, ".pkg": true, ".mpkg": true, ".dmg": true, ".workflow": true, ".action": true,
	".scpt": true, ".scptd": true, ".applescript": true, ".fileloc": true, ".inetloc": true, ".webloc": true,
	".url": true, ".prefpane": true, ".saver": true, ".mobileconfig": true, ".shortcut": true, ".osax": true,
	".kext": true, ".plugin": true, ".bundle": true, ".service": true, ".definition": true, ".itermcolors": true,
}

func (e *Editor) site(id string) (*Site, error) {
	if e.FindSite != nil {
		return e.FindSite(id)
	}
	st, err := LoadStore()
	if err != nil {
		return nil, err
	}
	return st.Find(id)
}

// acquire returns a connection to the site: the kept one if there is one
// (reused is then true), otherwise a new one.
func (e *Editor) acquire(site *Site) (ec *editConn, reused bool, err error) {
	take := func(ec *editConn) { // with e.mu held
		ec.refs++
		if ec.idle != nil {
			ec.idle.Stop()
			ec.idle = nil
		}
	}
	e.mu.Lock()
	if ec := e.conns[site.ID]; ec != nil {
		if Refresh(ec.c, site) {
			take(ec)
			e.mu.Unlock()
			return ec, true, nil
		}
		e.retire(site.ID, ec) // the site now points elsewhere
	}
	e.mu.Unlock()
	pw := ""
	if e.Password != nil {
		pw = e.Password(site.ID)
	}
	dial := Connect
	if e.Dial != nil {
		dial = e.Dial
	}
	c, err := dial(site, pw)
	if err != nil {
		return nil, false, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if ec := e.conns[site.ID]; ec != nil { // another upload connected meanwhile
		if Refresh(ec.c, site) {
			go c.Close()
			take(ec)
			return ec, false, nil
		}
		e.retire(site.ID, ec)
	}
	ec = &editConn{c: c, refs: 1}
	e.conns[site.ID] = ec
	return ec, false, nil
}

// release hands the connection back: a broken one is closed once nobody uses
// it, a good one is kept for editIdle.
func (e *Editor) release(siteID string, ec *editConn, broken bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ec.refs--
	if broken && !ec.dead {
		ec.dead = true
		if e.conns[siteID] == ec {
			delete(e.conns, siteID)
		}
	}
	if ec.refs > 0 {
		return
	}
	if ec.dead {
		go ec.c.Close()
		return
	}
	ec.idle = time.AfterFunc(editIdle, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if ec.refs == 0 && !ec.dead {
			ec.dead = true
			if e.conns[siteID] == ec {
				delete(e.conns, siteID)
			}
			go ec.c.Close()
		}
	})
}

// DropConn closes the kept connection to a site, e.g. after its settings
// changed.
func (e *Editor) DropConn(siteID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ec := e.conns[siteID]; ec != nil {
		e.retire(siteID, ec)
	}
}

// retire stops reusing a kept connection; it is closed now if idle, or by
// release when its last user is done. Callers hold e.mu.
func (e *Editor) retire(siteID string, ec *editConn) {
	if e.conns[siteID] == ec {
		delete(e.conns, siteID)
	}
	ec.dead = true
	if ec.idle != nil {
		ec.idle.Stop()
	}
	if ec.refs == 0 {
		go ec.c.Close()
	}
}

// withConn runs fn on a connection to the site. If a kept connection fails
// (the server may have closed it while idle) fn runs once more on a new one.
func (e *Editor) withConn(site *Site, fn func(Client) error) error {
	for attempt := 1; ; attempt++ {
		ec, reused, err := e.acquire(site)
		if err != nil {
			return err
		}
		err = fn(ec.c)
		e.release(site.ID, ec, err != nil)
		if err == nil || !reused || attempt == 2 {
			return err
		}
	}
}

// Open downloads the remote file, opens it in the editor and starts watching.
// If a local copy already exists with different content that this session did
// not upload (e.g. the site's local folder is the user's project), mode says
// which one wins; with EditAsk Open returns a *LocalDiffersError instead.
func (e *Editor) Open(siteID, remote, mode string) (EditSession, error) {
	site, err := e.site(siteID)
	if err != nil {
		return EditSession{}, err
	}
	local, keep := editLocalPath(site, remote)
	key := editKey(local)
	e.mu.Lock()
	err = e.otherOwner(key, site.ID, remote)
	// an upload running or done while we download makes what we download
	// older than the local copy: it must not be written over it
	var uploadsBefore int
	var busyBefore bool
	if k := e.sessions[key]; k != nil {
		uploadsBefore, busyBefore = k.Uploads, k.busy
	}
	orphanBefore := e.orphans[key] != nil
	e.mu.Unlock()
	if err != nil {
		return EditSession{}, err
	}
	dirMode, fileMode := os.FileMode(0o700), os.FileMode(0o600)
	if keep {
		dirMode, fileMode = 0o755, 0o644
	}
	if err := os.MkdirAll(filepath.Dir(local), dirMode); err != nil {
		return EditSession{}, err
	}
	var buf bytes.Buffer
	if err := e.withConn(site, func(c Client) error { buf.Reset(); return c.Retrieve(remote, &buf) }); err != nil {
		return EditSession{}, err
	}
	serverHash := sha256.Sum256(buf.Bytes())

	write, stale := true, false
	var replaced []byte // local copy the server's replaces
	if cur, err := os.ReadFile(local); err == nil {
		lh := sha256.Sum256(cur)
		e.mu.Lock()
		known := e.sessions[key]
		stale = orphanBefore || e.orphans[key] != nil ||
			known != nil && (busyBefore || known.busy || known.Uploads != uploadsBefore)
		synced := known != nil && known.hash == lh // nothing unsaved: safe to refresh
		e.mu.Unlock()
		switch {
		case lh == serverHash, mode == EditLocal, stale:
			write = false
		case mode == EditServer, synced:
			replaced = cur
		default:
			d := LocalDiff{Local: local, Remote: remote, LocalSize: int64(len(cur)), RemoteSize: int64(buf.Len())}
			if fi, err := os.Stat(local); err == nil {
				d.LocalMod = fi.ModTime()
			}
			e.withConn(site, func(c Client) error {
				re, err := c.Stat(remote)
				if err == nil {
					d.RemoteMod = re.ModTime
				}
				return nil
			})
			return EditSession{}, &LocalDiffersError{d}
		}
	}

	e.mu.Lock()
	if err := e.otherOwner(key, site.ID, remote); err != nil { // opened meanwhile
		e.mu.Unlock()
		return EditSession{}, err
	}
	s, exists := e.sessions[key]
	if !exists {
		s = &EditSession{ID: NewID(), SiteID: site.ID, SiteName: site.FullPath(), Remote: remote, Local: local, Keep: keep, Opened: time.Now()}
		e.sessions[key] = s
		dir := filepath.Dir(local)
		if e.dirs[dir] == 0 {
			e.watcher.Add(dir)
		}
		e.dirs[dir]++
	}
	prev := *s
	if !stale || !exists {
		s.hash = serverHash
		s.State, s.Error = "watching", ""
	}
	s.server = ServerOf(site)
	snap := *s
	e.mu.Unlock()

	// on failure nothing is left behind: a session the app does not show
	// would keep uploading every save of that file
	undo := func(err error) (EditSession, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.sessions[key] == s {
			if exists {
				s.hash, s.State, s.Error, s.server = prev.hash, prev.State, prev.Error, prev.server
			} else {
				e.drop(key, s)
			}
		}
		return EditSession{}, err
	}
	if write {
		if err := os.WriteFile(local, buf.Bytes(), fileMode); err != nil {
			return undo(err)
		}
	}
	if !stale { // a stale download is older than what this session uploaded
		if replaced != nil && !bytes.Equal(replaced, buf.Bytes()) {
			RecordFile(site, HistLocal, remote, replaced)
		}
		RecordFile(site, HistOpen, remote, buf.Bytes())
	}
	if err := e.launch(local); err != nil {
		return undo(err)
	}
	e.emit(snap)
	return snap, nil
}

// launch opens the local copy in the editor chosen in the settings, or in
// the default app for its type; files macOS would run open as text.
func (e *Editor) launch(local string) error {
	if e.Launch != nil {
		return e.Launch(local)
	}
	app := ""
	if e.App != nil {
		app = e.App()
	}
	return OpenFile(app, local)
}

// OpenFile opens a local file in app, or in the default app for its type;
// files macOS would run open as text.
func OpenFile(app, local string) error {
	if out, err := exec.Command("open", openArgs(app, local)...).CombinedOutput(); err != nil {
		// no default app for this extension: fall back to the text editor
		if out2, err2 := exec.Command("open", "-t", local).CombinedOutput(); err2 != nil {
			return fmt.Errorf("open: %s %s", out, out2)
		}
	}
	return nil
}

// openArgs are the arguments of "open" for the local copy.
func openArgs(app, local string) []string {
	switch {
	case app != "":
		return []string{"-a", app, local}
	case riskyExt[strings.ToLower(filepath.Ext(local))]:
		return []string{"-t", local}
	}
	return []string{local}
}

// drop forgets a session and stops watching its folder if no other session
// needs it. Callers hold e.mu.
func (e *Editor) drop(key string, s *EditSession) {
	dir := filepath.Dir(s.Local)
	e.dirs[dir]--
	if e.dirs[dir] <= 0 {
		e.watcher.Remove(dir)
		delete(e.dirs, dir)
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	delete(e.sessions, key)
}

// otherOwner fails if local is already the copy of another file being
// edited: two sites with the same local folder (production and staging of
// one project) map the same remote path to the same local file, and a shared
// session would upload the saves to the site that opened it first. Callers
// hold e.mu.
func (e *Editor) otherOwner(key, siteID, remote string) error {
	s := e.sessions[key]
	if s == nil || s.SiteID == siteID && path.Clean("/"+s.Remote) == path.Clean("/"+remote) {
		// the same file must not be open twice under two local copies (the
		// site's local folder was set or changed after it was opened): the
		// older window would upload over the newer work
		for k, o := range e.sessions {
			if k != key && o.SiteID == siteID && path.Clean("/"+o.Remote) == path.Clean("/"+remote) {
				return fmt.Errorf("%s è già aperto in modifica con la copia locale %s; chiudi quella modifica prima di riaprirlo", remote, o.Local)
			}
		}
		return nil
	}
	return fmt.Errorf("la copia locale %s è già aperta in modifica per %s:%s; chiudi quella modifica prima di aprire questo file", s.Local, s.SiteName, s.Remote)
}

func (e *Editor) Sessions() []EditSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []EditSession{}
	for _, s := range e.sessions {
		out = append(out, *s)
	}
	return out
}

// Close stops watching a session and deletes its local copy, unless it
// lives in the site's local folder or holds changes the server does not have
// (an upload failed or has not run yet): such a copy is the only one of the
// user's work, so it is kept and its path returned.
func (e *Editor) Close(id string) (kept string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, s := range e.sessions {
		if s.ID == id {
			if !s.Keep {
				if data, err := os.ReadFile(s.Local); err == nil && sha256.Sum256(data) != s.hash {
					kept = s.Local
				} else {
					os.Remove(s.Local)
				}
			}
			if s.busy {
				e.orphans[k] = s // its upload completes, then lets the key go
			}
			e.drop(k, s)
		}
	}
	return kept
}

func (e *Editor) emit(s EditSession) {
	if e.OnChange != nil {
		e.OnChange(s)
	}
}

func (e *Editor) loop() {
	for {
		select {
		case ev, ok := <-e.watcher.Events:
			if !ok {
				return
			}
			// editors save in place (Write) or atomically (Create/Rename)
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}
			key := editKey(ev.Name)
			e.mu.Lock()
			s := e.sessions[key]
			if s != nil {
				if s.timer != nil {
					s.timer.Stop()
				}
				local := ev.Name
				s.timer = time.AfterFunc(400*time.Millisecond, func() { e.upload(local) })
			}
			e.mu.Unlock()
		case <-e.watcher.Errors:
		}
	}
}

// upload sends the local file to the server. Uploads of one file never run
// in parallel: a save that arrives while one is running marks the session
// dirty and the running upload goes round again with the new content, so the
// server always ends up with the last save.
func (e *Editor) upload(local string) {
	key := editKey(local)
	e.mu.Lock()
	s := e.sessions[key]
	if s == nil || s.busy || e.orphans[key] != nil {
		if s != nil {
			s.dirty = true // after the running upload (or the closed session's)
		}
		e.mu.Unlock()
		return
	}
	s.busy = true
	e.mu.Unlock()
	for {
		e.uploadOnce(key, s)
		e.mu.Lock()
		if e.sessions[key] != s {
			// closed meanwhile (and maybe reopened: that session is not
			// this one, and its saves waited for this upload)
			s.busy = false
			if e.orphans[key] == s {
				delete(e.orphans, key)
				if ns := e.sessions[key]; ns != nil && ns.dirty && !ns.busy {
					ns.dirty = false
					go e.upload(ns.Local)
				}
			}
			e.mu.Unlock()
			return
		}
		if !s.dirty {
			s.busy = false
			e.mu.Unlock()
			return
		}
		s.dirty = false
		e.mu.Unlock()
	}
}

// uploadOnce uploads the current content of session s. Once s is closed it
// no longer starts, nor reports, anything.
func (e *Editor) uploadOnce(key string, s *EditSession) {
	e.mu.Lock()
	if e.sessions[key] != s {
		e.mu.Unlock()
		return
	}
	local := s.Local
	e.mu.Unlock()
	data, err := os.ReadFile(local)
	if err != nil {
		return // file mid-replace; next event will retry
	}
	h := sha256.Sum256(data)
	e.mu.Lock()
	if e.sessions[key] != s || s.hash == h {
		e.mu.Unlock()
		return
	}
	s.State = "uploading"
	siteID, remote, server := s.SiteID, s.Remote, s.server
	snap := *s
	e.mu.Unlock()
	e.emit(snap)

	var site *Site
	err = func() error {
		var err error
		site, err = e.site(siteID)
		if err != nil {
			return err
		}
		if server != "" && ServerOf(site) != server {
			// the site now points to another server or account: the file
			// was opened from the old one and must not land on the new one
			return fmt.Errorf("il sito ora punta a un altro server o utente: chiudi questa modifica e riapri il file")
		}
		return e.withConn(site, func(c Client) error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			var n int64
			existing, err := Existing(c, remote)
			if err != nil {
				return err
			}
			return StoreFile(c, remote, countingReader{bytes.NewReader(data), counter{ctx: ctx, n: &n}, int64(len(data))}, LoadSettings().AtomicUploads, existing)
		})
	}()

	if err == nil {
		RecordFile(site, HistEdit, remote, data)
	}
	e.mu.Lock()
	if err != nil {
		s.State, s.Error = "error", err.Error()
	} else {
		s.State, s.Error = "watching", ""
		s.hash = h
		s.Uploads++
		s.LastUpload = time.Now()
	}
	snap = *s
	open := e.sessions[key] == s
	e.mu.Unlock()
	if open {
		e.emit(snap)
	}
}
