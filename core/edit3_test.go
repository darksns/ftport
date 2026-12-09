package core

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// An open edit does not upload to another server after the site is changed
// to point there (production became staging, a new hosting).
func TestEditStopsAfterHostChange(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", Host: "old.example.com", RemotePath: "/www"}
	ed := newTestEditor(t, fs, site)
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	moved := *site
	moved.Host = "new.example.com"
	ed.FindSite = func(string) (*Site, error) { return &moved, nil }
	os.WriteFile(s.Local, []byte("v1"), 0o600)
	ed.upload(s.Local)
	got := ed.Sessions()[0]
	if fs.get("/www/a.php") != "v0" || got.State != "error" || !strings.Contains(got.Error, "altro server") {
		t.Errorf("server=%q state=%s err=%s", fs.get("/www/a.php"), got.State, got.Error)
	}
	// the same server written differently is the same server
	same := *site
	same.Host, same.Port = "OLD.example.com.", 21
	ed.FindSite = func(string) (*Site, error) { return &same, nil }
	ed.upload(s.Local)
	if fs.get("/www/a.php") != "v1" {
		t.Errorf("same server: %q", fs.get("/www/a.php"))
	}
}

// When the editor cannot be opened, no session is left watching the file.
func TestEditFailedOpenLeavesNoSession(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www"}
	ed := newTestEditor(t, fs, site)
	ed.Launch = func(string) error { return errors.New("no app") }
	if _, err := ed.Open("x", "/www/a.php", EditAsk); err == nil {
		t.Fatal("open succeeded")
	}
	if n := len(ed.Sessions()); n != 0 {
		t.Fatalf("%d hidden sessions", n)
	}
	ed.mu.Lock()
	dirs := len(ed.dirs)
	ed.mu.Unlock()
	if dirs != 0 {
		t.Errorf("still watching %d folders", dirs)
	}
}

// slowStore blocks uploads until release is closed.
type slowStore struct {
	memClient
	started chan struct{}
	release chan struct{}
}

func (c slowStore) Store(p string, r io.Reader) error {
	if !strings.Contains(p, "ftport-part") {
		select {
		case c.started <- struct{}{}:
		default:
		}
		<-c.release
	}
	return c.memClient.Store(p, r)
}

func (c slowStore) StoreFrom(p string, r io.Reader, _ int64) error { return c.Store(p, r) }

// Opening a file again while its last save is being uploaded keeps the local
// copy: what the server has at that moment is older.
func TestEditReopenDuringUpload(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www"}
	ed := newTestEditor(t, fs, site)
	sc := slowStore{memClient{fs}, make(chan struct{}, 1), make(chan struct{})}
	ed.Dial = func(*Site, string) (Client, error) { return sc, nil }
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(s.Local, []byte("v1"), 0o600)
	done := make(chan struct{})
	go func() { ed.upload(s.Local); close(done) }()
	select {
	case <-sc.started:
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not start")
	}
	if _, err := ed.Open("x", "/www/a.php", EditAsk); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(s.Local); string(b) != "v1" {
		t.Errorf("local copy reverted to %q", b)
	}
	close(sc.release)
	<-done
	if b, _ := os.ReadFile(s.Local); string(b) != "v1" || fs.get("/www/a.php") != "v1" {
		t.Errorf("local=%q server=%q", b, fs.get("/www/a.php"))
	}
	if got := ed.Sessions()[0]; got.State != "watching" {
		t.Errorf("state %s %s", got.State, got.Error)
	}
}

// On a case-insensitive Mac volume a save reported with the case the file
// has on disk is uploaded, and a remote file differing only in case cannot
// take over the same local copy.
func TestEditCaseInsensitiveCopy(t *testing.T) {
	dir := t.TempDir()
	if !caseInsensitive(dir) {
		t.Skip("case-sensitive volume")
	}
	fs := newMemFS()
	fs.put("/www/config.php", "server")
	fs.put("/www/Config.PHP", "other file")
	site := &Site{ID: "x", RemotePath: "/www", LocalPath: dir}
	ed := newTestEditor(t, fs, site)
	os.WriteFile(filepath.Join(dir, "Config.php"), []byte("server"), 0o644) // on disk with another case
	if _, err := ed.Open("x", "/www/config.php", EditAsk); err != nil {
		t.Fatal(err)
	}
	onDisk := filepath.Join(dir, "Config.php")
	os.WriteFile(onDisk, []byte("saved"), 0o644)
	ed.upload(onDisk) // the watcher reports the name as it is on disk
	if fs.get("/www/config.php") != "saved" {
		t.Errorf("save not uploaded: %q", fs.get("/www/config.php"))
	}
	if _, err := ed.Open("x", "/www/Config.PHP", EditServer); err == nil {
		t.Error("two remote files share one local copy")
	}
	if b, _ := os.ReadFile(onDisk); string(b) != "saved" || fs.get("/www/Config.PHP") != "other file" {
		t.Errorf("local=%q other=%q", b, fs.get("/www/Config.PHP"))
	}
}

// Files macOS would run are opened as text, unless an editor is chosen.
func TestEditOpenArgs(t *testing.T) {
	for local, want := range map[string][]string{
		"/c/x.command":  {"-t", "/c/x.command"},
		"/c/run.JAR":    {"-t", "/c/run.JAR"},
		"/c/a.terminal": {"-t", "/c/a.terminal"},
		"/c/index.php":  {"/c/index.php"},
		"/c/style.css":  {"/c/style.css"},
	} {
		if got := openArgs("", local); !slices.Equal(got, want) {
			t.Errorf("%s: %v", local, got)
		}
	}
	if got := openArgs("BBEdit", "/c/x.command"); !slices.Equal(got, []string{"-a", "BBEdit", "/c/x.command"}) {
		t.Errorf("with app: %v", got)
	}
}
