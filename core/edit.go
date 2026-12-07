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

	hash  [32]byte // content the server has, as far as this session knows
	timer *time.Timer
	busy  bool // an upload is running
	dirty bool // the file was saved again while uploading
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
	sessions map[string]*EditSession // by local path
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
	e := &Editor{sessions: map[string]*EditSession{}, watcher: w, dirs: map[string]int{}, conns: map[string]*editConn{}}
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
	e.mu.Lock()
	err = e.otherOwner(local, site.ID, remote)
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

	write := true
	if cur, err := os.ReadFile(local); err == nil {
		lh := sha256.Sum256(cur)
		e.mu.Lock()
		known := e.sessions[local]
		synced := known != nil && known.hash == lh // nothing unsaved: safe to refresh
		e.mu.Unlock()
		switch {
		case lh == serverHash, mode == EditLocal:
			write = false
		case mode == EditServer, synced:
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
	if err := e.otherOwner(local, site.ID, remote); err != nil { // opened meanwhile
		e.mu.Unlock()
		return EditSession{}, err
	}
	s, exists := e.sessions[local]
	if !exists {
		s = &EditSession{ID: NewID(), SiteID: site.ID, SiteName: site.FullPath(), Remote: remote, Local: local, Keep: keep, Opened: time.Now()}
		e.sessions[local] = s
	}
	s.hash = serverHash
	s.State, s.Error = "watching", ""
	dir := filepath.Dir(local)
	if e.dirs[dir] == 0 {
		e.watcher.Add(dir)
	}
	if !exists {
		e.dirs[dir]++
	}
	snap := *s
	e.mu.Unlock()

	if write {
		if err := os.WriteFile(local, buf.Bytes(), fileMode); err != nil {
			return EditSession{}, err
		}
	}
	if e.Launch != nil {
		e.emit(snap)
		return snap, e.Launch(local)
	}
	args := []string{}
	if e.App != nil && e.App() != "" {
		args = append(args, "-a", e.App())
	}
	args = append(args, local)
	if out, err := exec.Command("open", args...).CombinedOutput(); err != nil {
		// no default app for this extension: fall back to the text editor
		if out2, err2 := exec.Command("open", "-t", local).CombinedOutput(); err2 != nil {
			return snap, fmt.Errorf("open: %s %s", out, out2)
		}
	}
	e.emit(snap)
	return snap, nil
}

// otherOwner fails if local is already the copy of another file being
// edited: two sites with the same local folder (production and staging of
// one project) map the same remote path to the same local file, and a shared
// session would upload the saves to the site that opened it first. Callers
// hold e.mu.
func (e *Editor) otherOwner(local, siteID, remote string) error {
	s := e.sessions[local]
	if s == nil || s.SiteID == siteID && path.Clean("/"+s.Remote) == path.Clean("/"+remote) {
		return nil
	}
	return fmt.Errorf("la copia locale %s è già aperta in modifica per %s:%s; chiudi quella modifica prima di aprire questo file", local, s.SiteName, s.Remote)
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
			dir := filepath.Dir(k)
			e.dirs[dir]--
			if e.dirs[dir] <= 0 {
				e.watcher.Remove(dir)
				delete(e.dirs, dir)
			}
			if s.timer != nil {
				s.timer.Stop()
			}
			if !s.Keep {
				if data, err := os.ReadFile(k); err == nil && sha256.Sum256(data) != s.hash {
					kept = k
				} else {
					os.Remove(k)
				}
			}
			delete(e.sessions, k)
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
			e.mu.Lock()
			s := e.sessions[ev.Name]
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
	e.mu.Lock()
	s := e.sessions[local]
	if s == nil || s.busy {
		if s != nil {
			s.dirty = true
		}
		e.mu.Unlock()
		return
	}
	s.busy = true
	e.mu.Unlock()
	for {
		e.uploadOnce(local)
		e.mu.Lock()
		s = e.sessions[local]
		if s == nil || !s.dirty {
			if s != nil {
				s.busy = false
			}
			e.mu.Unlock()
			return
		}
		s.dirty = false
		e.mu.Unlock()
	}
}

func (e *Editor) uploadOnce(local string) {
	data, err := os.ReadFile(local)
	if err != nil {
		return // file mid-replace; next event will retry
	}
	h := sha256.Sum256(data)
	e.mu.Lock()
	s := e.sessions[local]
	if s == nil || s.hash == h {
		e.mu.Unlock()
		return
	}
	s.State = "uploading"
	siteID, remote := s.SiteID, s.Remote
	snap := *s
	e.mu.Unlock()
	e.emit(snap)

	err = func() error {
		site, err := e.site(siteID)
		if err != nil {
			return err
		}
		return e.withConn(site, func(c Client) error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			var n int64
			var existing *Entry
			// Lstat: a symlink must be written through, not replaced
			if e, err := Lstat(c, remote); err == nil {
				existing = &e
			}
			return StoreFile(c, remote, countingReader{bytes.NewReader(data), counter{ctx: ctx, n: &n}, int64(len(data))}, LoadSettings().AtomicUploads, existing)
		})
	}()

	e.mu.Lock()
	if s = e.sessions[local]; s == nil {
		e.mu.Unlock()
		return
	}
	if err != nil {
		s.State, s.Error = "error", err.Error()
	} else {
		s.State, s.Error = "watching", ""
		s.hash = h
		s.Uploads++
		s.LastUpload = time.Now()
	}
	snap = *s
	e.mu.Unlock()
	e.emit(snap)
}
