package core

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gate holds uploads until it is opened, and can make them fail.
type gate struct {
	started chan string
	release chan struct{}
	hold    atomic.Bool
	fail    atomic.Bool
	once    sync.Once
}

func newGate() *gate {
	g := &gate{started: make(chan string, 1), release: make(chan struct{})}
	g.hold.Store(true)
	return g
}

func (g *gate) open() {
	g.once.Do(func() { g.hold.Store(false); close(g.release) })
}

func (g *gate) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not start")
	}
}

// gateClient is a memClient whose uploads go through a gate, and whose
// downloads can run a hook between reading the file and returning it.
type gateClient struct {
	memClient
	g          *gate
	onRetrieve func()
}

func (c gateClient) Store(p string, r io.Reader) error {
	if c.g.hold.Load() {
		select {
		case c.g.started <- p:
		default:
		}
		<-c.g.release
	}
	if c.g.fail.Load() {
		io.Copy(io.Discard, r)
		return errors.New("connessione interrotta")
	}
	return c.memClient.Store(p, r)
}

func (c gateClient) Retrieve(p string, w io.Writer) error {
	var buf bytes.Buffer
	if err := c.memClient.Retrieve(p, &buf); err != nil {
		return err
	}
	if c.onRetrieve != nil {
		c.onRetrieve()
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func orphanCount(ed *Editor) int {
	ed.mu.Lock()
	defer ed.mu.Unlock()
	return len(ed.orphans)
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readFile(p string) string { b, _ := os.ReadFile(p); return string(b) }

// waitServer waits for the server to have want at p. The editor's watcher is
// real: a save also starts an upload of its own, which a direct call to
// upload may find running and leave to it.
func waitServer(t *testing.T, fs *memFS, p, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for fs.get(p) != want {
		if time.Now().After(deadline) {
			t.Fatalf("server has %q, want %q", fs.get(p), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Production and staging share the local folder. A production file closed
// while its save is uploading still owns the local copy: opening the same
// path from staging must not take that copy (production's content) as
// staging's own, nor skip the question once the upload is over.
func TestEditOrphanOwnsSharedCopy(t *testing.T) {
	proj := t.TempDir()
	prod, stag := newMemFS(), newMemFS()
	prod.put("/www/config.php", "PROD")
	stag.put("/www/config.php", "STAGING")
	sites := map[string]*Site{
		"prod": {ID: "prod", Name: "prod", Host: "prod.example.com", RemotePath: "/www", LocalPath: proj},
		"stag": {ID: "stag", Name: "stag", Host: "stag.example.com", RemotePath: "/www", LocalPath: proj},
	}
	ed := newTestEditor(t, prod, sites["prod"])
	g := newGate()
	g.hold.Store(false)
	ed.FindSite = func(id string) (*Site, error) { return sites[id], nil }
	ed.Dial = func(s *Site, _ string) (Client, error) {
		if s.ID == "prod" {
			return gateClient{memClient: memClient{prod}, g: g}, nil
		}
		return memClient{stag}, nil
	}
	a, err := ed.Open("prod", "/www/config.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	g.hold.Store(true)
	os.WriteFile(a.Local, []byte("PROD edited"), 0o644)
	go ed.upload(a.Local)
	g.waitStarted(t)
	ed.Close(a.ID)

	for _, mode := range []string{EditAsk, EditServer, EditLocal} {
		if _, err := ed.Open("stag", "/www/config.php", mode); err == nil || !strings.Contains(err.Error(), "in caricamento") {
			t.Fatalf("staging opened the copy of the production upload (%q): %v", mode, err)
		}
	}
	if n := len(ed.Sessions()); n != 0 {
		t.Fatalf("%d sessions", n)
	}
	g.open()
	waitUntil(t, "the production upload", func() bool { return orphanCount(ed) == 0 })
	if prod.get("/www/config.php") != "PROD edited" || stag.get("/www/config.php") != "STAGING" {
		t.Fatalf("prod=%q staging=%q", prod.get("/www/config.php"), stag.get("/www/config.php"))
	}
	// the copy now differs from staging and no session of staging made it:
	// the question is asked
	_, err = ed.Open("stag", "/www/config.php", EditAsk)
	var ld *LocalDiffersError
	if !errors.As(err, &ld) {
		t.Fatalf("want LocalDiffersError, got %v", err)
	}
	if readFile(a.Local) != "PROD edited" {
		t.Fatalf("local copy %q", readFile(a.Local))
	}
}

// A closed session uploading to the server the site pointed to before also
// owns its copy: the file is not reopened for the new server meanwhile.
func TestEditOrphanOfOldServer(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", Host: "old.example.com", RemotePath: "/www"}
	ed := newTestEditor(t, fs, site)
	g := newGate()
	g.hold.Store(false)
	ed.Dial = func(*Site, string) (Client, error) { return gateClient{memClient: memClient{fs}, g: g}, nil }
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	g.hold.Store(true)
	os.WriteFile(s.Local, []byte("v1"), 0o600)
	go ed.upload(s.Local)
	g.waitStarted(t)
	ed.Close(s.ID)
	moved := *site
	moved.Host = "new.example.com"
	ed.FindSite = func(string) (*Site, error) { return &moved, nil }
	if _, err := ed.Open("x", "/www/a.php", EditAsk); err == nil || !strings.Contains(err.Error(), "in caricamento") {
		t.Fatalf("reopened for the new server during the old upload: %v", err)
	}
	g.open()
	waitUntil(t, "the upload", func() bool { return orphanCount(ed) == 0 })
}

// Reopening a file while the closed session's save is uploading: once that
// upload lands, a save going back to the content the server had before must
// still be uploaded.
func TestEditReopenOverOrphanRevert(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "O")
	site := &Site{ID: "x", RemotePath: "/www"}
	ed := newTestEditor(t, fs, site)
	g := newGate()
	g.hold.Store(false)
	ed.Dial = func(*Site, string) (Client, error) { return gateClient{memClient: memClient{fs}, g: g}, nil }
	s1, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	g.hold.Store(true)
	os.WriteFile(s1.Local, []byte("X"), 0o600)
	go ed.upload(s1.Local)
	g.waitStarted(t)
	ed.Close(s1.ID)
	s2, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	if readFile(s2.Local) != "X" {
		t.Fatalf("reopening replaced the copy being uploaded: %q", readFile(s2.Local))
	}
	g.open()
	waitUntil(t, "the closed session's upload", func() bool { return orphanCount(ed) == 0 })
	if fs.get("/www/a.php") != "X" {
		t.Fatalf("server has %q", fs.get("/www/a.php"))
	}
	os.WriteFile(s2.Local, []byte("O"), 0o600)
	ed.upload(s2.Local)
	waitServer(t, fs, "/www/a.php", "O")
}

// The same, when the closed session's upload ends while the reopening is
// still downloading the file: the download is older than that upload.
func TestEditReopenOrphanEndsDuringDownload(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "O")
	site := &Site{ID: "x", RemotePath: "/www"}
	ed := newTestEditor(t, fs, site)
	g := newGate()
	g.hold.Store(false)
	gc := gateClient{memClient: memClient{fs}, g: g}
	ed.Dial = func(*Site, string) (Client, error) { return gc, nil }
	s1, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	g.hold.Store(true)
	os.WriteFile(s1.Local, []byte("X"), 0o600)
	go ed.upload(s1.Local)
	g.waitStarted(t)
	ed.Close(s1.ID)
	var once sync.Once
	gc.onRetrieve = func() { // the file was read ("O"); now the upload lands
		once.Do(func() {
			g.open()
			waitUntil(t, "the closed session's upload", func() bool { return orphanCount(ed) == 0 })
		})
	}
	ed.DropConn("x") // the next connection has the hook
	s2, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	if fs.get("/www/a.php") != "X" || readFile(s2.Local) != "X" {
		t.Fatalf("server=%q local=%q", fs.get("/www/a.php"), readFile(s2.Local))
	}
	os.WriteFile(s2.Local, []byte("O"), 0o600)
	ed.upload(s2.Local)
	waitServer(t, fs, "/www/a.php", "O")
}

// Saves made while an upload runs are uploaded after it even when the
// session is closed before it ends.
func TestEditOrphanUploadsLastSave(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www", LocalPath: t.TempDir()}
	ed := newTestEditor(t, fs, site)
	g := newGate()
	g.hold.Store(false)
	ed.Dial = func(*Site, string) (Client, error) { return gateClient{memClient: memClient{fs}, g: g}, nil }
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	g.hold.Store(true)
	os.WriteFile(s.Local, []byte("v1"), 0o644)
	go ed.upload(s.Local)
	g.waitStarted(t)
	os.WriteFile(s.Local, []byte("v2"), 0o644)
	ed.upload(s.Local) // returns at once: the running upload takes it
	ed.Close(s.ID)
	g.open()
	waitUntil(t, "the closed session's upload", func() bool { return orphanCount(ed) == 0 })
	waitServer(t, fs, "/www/a.php", "v2")

	// a save whose upload was still waiting for the editor to finish
	// writing (the 400 ms after the event) when the session was closed
	s, err = ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	g = newGate()
	ed.DropConn("x") // the next connection goes through the new gate
	os.WriteFile(s.Local, []byte("v3"), 0o644)
	go ed.upload(s.Local)
	g.waitStarted(t)
	os.WriteFile(s.Local, []byte("v4"), 0o644)
	ed.mu.Lock()
	ed.sessions[editKey(s.Local)].timer = time.AfterFunc(time.Hour, func() {})
	ed.mu.Unlock()
	ed.Close(s.ID)
	g.open()
	waitUntil(t, "the closed session's upload", func() bool { return orphanCount(ed) == 0 })
	waitServer(t, fs, "/www/a.php", "v4")
}

// An upload that fails after its session was closed is reported, and the
// local copy holding that work is kept.
func TestEditOrphanFailureReported(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www"} // the copy is in the cache
	ed := newTestEditor(t, fs, site)
	var mu sync.Mutex
	var events []EditSession
	ed.OnChange = func(s EditSession) { mu.Lock(); events = append(events, s); mu.Unlock() }
	errorFor := func(id string) *EditSession {
		mu.Lock()
		defer mu.Unlock()
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].ID == id && events[i].State == "error" {
				return &events[i]
			}
		}
		return nil
	}
	g := newGate()
	g.hold.Store(false)
	ed.Dial = func(*Site, string) (Client, error) { return gateClient{memClient: memClient{fs}, g: g}, nil }
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	g.hold.Store(true)
	g.fail.Store(true)
	os.WriteFile(s.Local, []byte("v1"), 0o600)
	go ed.upload(s.Local)
	g.waitStarted(t)
	ed.Close(s.ID)
	g.open()
	waitUntil(t, "the failure report", func() bool { return errorFor(s.ID) != nil })
	if ev := errorFor(s.ID); !strings.Contains(ev.Error, "connessione interrotta") || !strings.Contains(ev.Error, s.Local) {
		t.Fatalf("report: %q", ev.Error)
	}
	if readFile(s.Local) != "v1" || fs.get("/www/a.php") != "v0" {
		t.Fatalf("local=%q server=%q", readFile(s.Local), fs.get("/www/a.php"))
	}

	// reopened meanwhile: the new session says it, and its next save is
	// uploaded whatever it holds
	ed.DropConn("x")
	g = newGate()
	g.fail.Store(true)
	s2, err := ed.Open("x", "/www/a.php", EditLocal)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(s2.Local, []byte("v2"), 0o600)
	go ed.upload(s2.Local)
	g.waitStarted(t)
	ed.Close(s2.ID)
	s3, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	g.open()
	waitUntil(t, "the report on the reopened session", func() bool { return errorFor(s3.ID) != nil })
	waitUntil(t, "the reopened session in error", func() bool {
		ss := ed.Sessions()
		return len(ss) == 1 && ss[0].ID == s3.ID && ss[0].State == "error"
	})
	if errorFor(s2.ID) != nil {
		t.Fatal("the closed session was reported though the reopened one took over")
	}
	g.fail.Store(false)
	ed.upload(s3.Local) // the content did not change since the session opened
	waitServer(t, fs, "/www/a.php", "v2")
	waitUntil(t, "the reopened session watching", func() bool { return ed.Sessions()[0].State == "watching" })
}

// With no editor chosen, files macOS could run open as text: without an
// extension (artisan, bin/console) or with an execute bit.
func TestEditOpenArgsRunnable(t *testing.T) {
	dir := t.TempDir()
	files := map[string]os.FileMode{"artisan": 0o644, "console": 0o755, "deploy.php": 0o755, "index.php": 0o644, ".htaccess": 0o644, "style.css": 0o640}
	for name, mode := range files {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte("#!/bin/sh\necho hi\n"), mode)
		os.Chmod(p, mode)
	}
	for name, text := range map[string]bool{"artisan": true, "console": true, "deploy.php": true, ".htaccess": true, "index.php": false, "style.css": false} {
		p := filepath.Join(dir, name)
		want := []string{p}
		if text {
			want = []string{"-t", p}
		}
		if got := openArgs("", p); !slices.Equal(got, want) {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got := openArgs("", "/c/notes"); !slices.Equal(got, []string{"-t", "/c/notes"}) {
		t.Errorf("missing file without extension: %v", got)
	}
	if got := openArgs("BBEdit", filepath.Join(dir, "artisan")); got[0] != "-a" {
		t.Errorf("with app: %v", got)
	}
}

// When the folder of the copy cannot be watched, the open fails and leaves
// no session behind, nor a folder counted as watched.
func TestEditWatchFailureFailsOpen(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www"}
	ed := newTestEditor(t, fs, site)
	ed.watcher.Close()
	if _, err := ed.Open("x", "/www/a.php", EditAsk); err == nil {
		t.Fatal("open succeeded without watching the copy")
	}
	if n := len(ed.Sessions()); n != 0 {
		t.Fatalf("%d hidden sessions", n)
	}
	ed.mu.Lock()
	dirs := len(ed.dirs)
	ed.mu.Unlock()
	if dirs != 0 {
		t.Errorf("%d folders counted as watched", dirs)
	}
}
