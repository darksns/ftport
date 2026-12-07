package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	State      string    `json:"state"` // watching | uploading | error
	Error      string    `json:"error,omitempty"`

	hash  [32]byte
	timer *time.Timer
}

type Editor struct {
	mu       sync.Mutex
	sessions map[string]*EditSession // by local path
	watcher  *fsnotify.Watcher
	dirs     map[string]int
	OnChange func(EditSession)
	Password func(siteID string) string
	App      func() string            // editor app name; "" = macOS default
	Launch   func(local string) error // overrides how the file is opened (tests)
}

func NewEditor() (*Editor, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	e := &Editor{sessions: map[string]*EditSession{}, watcher: w, dirs: map[string]int{}}
	go e.loop()
	return e, nil
}

func editCacheDir() string {
	return filepath.Join(os.Getenv("HOME"), "Library", "Caches", "FTPort", "edit")
}

func (e *Editor) connect(siteID string) (*Site, Client, error) {
	st, err := LoadStore()
	if err != nil {
		return nil, nil, err
	}
	site, err := st.Find(siteID)
	if err != nil {
		return nil, nil, err
	}
	pw := ""
	if e.Password != nil {
		pw = e.Password(site.ID)
	}
	c, err := Connect(site, pw)
	return site, c, err
}

// Open downloads the remote file, opens it in the editor and starts watching.
func (e *Editor) Open(siteID, remote string) (EditSession, error) {
	site, c, err := e.connect(siteID)
	if err != nil {
		return EditSession{}, err
	}
	defer c.Close()
	local := filepath.Join(editCacheDir(), site.ID, filepath.FromSlash(remote))
	if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
		return EditSession{}, err
	}
	var buf bytes.Buffer
	if err := c.Retrieve(remote, &buf); err != nil {
		return EditSession{}, err
	}

	e.mu.Lock()
	s, exists := e.sessions[local]
	if !exists {
		s = &EditSession{ID: NewID(), SiteID: site.ID, SiteName: site.FullPath(), Remote: remote, Local: local, Opened: time.Now()}
		e.sessions[local] = s
	}
	s.hash = sha256.Sum256(buf.Bytes())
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

	if err := os.WriteFile(local, buf.Bytes(), 0o600); err != nil {
		return EditSession{}, err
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

func (e *Editor) Sessions() []EditSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []EditSession{}
	for _, s := range e.sessions {
		out = append(out, *s)
	}
	return out
}

// Close stops watching a session and deletes its local copy.
func (e *Editor) Close(id string) {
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
			os.Remove(k)
			delete(e.sessions, k)
		}
	}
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

func (e *Editor) upload(local string) {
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
		_, c, err := e.connect(siteID)
		if err != nil {
			return err
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		var n int64
		var existing *Entry
		if e, err := c.Stat(remote); err == nil {
			existing = &e
		}
		return StoreFile(c, remote, countingReader{bytes.NewReader(data), counter{ctx: ctx, n: &n}}, LoadSettings().AtomicUploads, existing)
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
