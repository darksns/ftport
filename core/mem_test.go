package core

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// memFS is an in-memory remote server shared by every memClient "connection".
type memFS struct {
	mu         sync.Mutex
	files      map[string]*memFile // clean absolute path → file or dir
	exact      bool                // what ExactTimes reports
	canSetTime bool                // whether SetModTime works (MFMT)
	storeHook  func(p string)      // called at the start of every Store
	dials      int32               // connections opened by the editor
}

type memFile struct {
	data []byte
	mod  time.Time
	dir  bool
	mode uint32
}

func newMemFS() *memFS {
	return &memFS{files: map[string]*memFile{"/": {dir: true}}, exact: true, canSetTime: true}
}

func (fs *memFS) put(p, data string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for d := path.Dir(p); d != "/"; d = path.Dir(d) {
		fs.files[d] = &memFile{dir: true}
	}
	fs.files[p] = &memFile{data: []byte(data), mod: time.Now()}
}

func (fs *memFS) get(p string) string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if f := fs.files[p]; f != nil {
		return string(f.data)
	}
	return ""
}

type memClient struct{ fs *memFS }

func (c memClient) entry(p string, f *memFile) Entry {
	return Entry{Name: path.Base(p), Path: p, IsDir: f.dir, Size: int64(len(f.data)), ModTime: f.mod}
}

func (c memClient) List(dir string) ([]Entry, error) {
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	dir = path.Clean(dir)
	if f := c.fs.files[dir]; f == nil || !f.dir {
		return nil, fmt.Errorf("%s: %w", dir, ErrNotFound)
	}
	out := []Entry{}
	for p, f := range c.fs.files {
		if p != "/" && path.Dir(p) == dir {
			out = append(out, c.entry(p, f))
		}
	}
	sortEntries(out)
	return out, nil
}

func (c memClient) Stat(p string) (Entry, error) {
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	p = path.Clean(p)
	f := c.fs.files[p]
	if f == nil {
		return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound)
	}
	return c.entry(p, f), nil
}

func (c memClient) Retrieve(p string, w io.Writer) error {
	c.fs.mu.Lock()
	f := c.fs.files[path.Clean(p)]
	c.fs.mu.Unlock()
	if f == nil || f.dir {
		return fmt.Errorf("%s: %w", p, ErrNotFound)
	}
	_, err := w.Write(f.data)
	return err
}

func (c memClient) Store(p string, r io.Reader) error {
	if c.fs.storeHook != nil {
		c.fs.storeHook(p)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	mode := uint32(0o644) // a new file gets the server's default
	if f := c.fs.files[path.Clean(p)]; f != nil {
		mode = f.mode // written in place: same file, same permissions
	}
	c.fs.files[path.Clean(p)] = &memFile{data: data, mod: time.Now(), mode: mode}
	return nil
}

func (c memClient) Mkdir(p string) error {
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	c.fs.files[path.Clean(p)] = &memFile{dir: true}
	return nil
}

func (c memClient) Remove(p string) error {
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	delete(c.fs.files, path.Clean(p))
	return nil
}

func (c memClient) RemoveDir(p string) error { return c.Remove(p) }

func (c memClient) Rename(a, b string) error {
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	f := c.fs.files[path.Clean(a)]
	if f == nil {
		return fmt.Errorf("%s: %w", a, ErrNotFound)
	}
	delete(c.fs.files, path.Clean(a))
	c.fs.files[path.Clean(b)] = f
	return nil
}

func (c memClient) Replace(tmp, target string) error { return c.Rename(tmp, target) }
func (c memClient) Chmod(p string, m uint32) error {
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	if f := c.fs.files[path.Clean(p)]; f != nil {
		f.mode = m
		return nil
	}
	return fmt.Errorf("%s: %w", p, ErrNotFound)
}
func (c memClient) Home() string     { return "/" }
func (c memClient) Close() error     { return nil }
func (c memClient) ExactTimes() bool { return c.fs.exact }

func (c memClient) SetModTime(p string, t time.Time) error {
	if !c.fs.canSetTime {
		return errors.New("MFMT not supported")
	}
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	if f := c.fs.files[path.Clean(p)]; f != nil {
		f.mod = t
	}
	return nil
}

// ---------------------------------------------------------------- tests

func TestNeedsTransfer(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	cases := []struct {
		name             string
		srcMod, dstMod   time.Time
		srcSize, dstSize int64
		exact, want      bool
	}{
		{"exact, same", old, old, 5, 5, true, false},
		{"exact, dst newer", old, now, 5, 5, true, true},
		{"exact, src newer", now, old, 5, 5, true, true},
		{"inexact, dst newer (uploaded later)", old, now, 5, 5, false, false},
		{"inexact, src newer", now, old, 5, 5, false, true},
		{"inexact, size differs", old, now, 5, 6, false, true},
		{"inexact, within tolerance", now, now.Add(-time.Second), 5, 5, false, false},
	}
	for _, c := range cases {
		got, _ := needsTransfer(PolicyChanged, c.srcSize, c.srcMod, true, c.dstSize, c.dstMod, c.exact)
		if got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// A sync up to a server that cannot set modification times must not
// re-upload everything at every run.
func TestSyncUpIsStable(t *testing.T) {
	for _, tc := range []struct {
		name              string
		exact, canSetTime bool
	}{
		{"MLSD+MFMT", true, true},
		{"no MFMT", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FTPORT_HOME", t.TempDir())
			local := t.TempDir()
			past := time.Now().Add(-2 * time.Hour)
			for _, f := range []string{"a.php", "sub/b.css"} {
				p := filepath.Join(local, filepath.FromSlash(f))
				os.MkdirAll(filepath.Dir(p), 0o755)
				os.WriteFile(p, []byte("content "+f), 0o644)
				os.Chtimes(p, past, past)
			}
			fs := newMemFS()
			fs.exact, fs.canSetTime = tc.exact, tc.canSetTime
			c := memClient{fs}

			items, err := PlanSync(c, local, "/site", "up", false, nil)
			if err != nil {
				t.Fatal(err)
			}
			if s := Summarize(items); s.Transfers != 2 {
				t.Fatalf("first plan: %d transfers, want 2", s.Transfers)
			}
			if err := Run(t.Context(), c, items, Opts{Atomic: true}, nil); err != nil {
				t.Fatal(err)
			}
			items, _ = PlanSync(c, local, "/site", "up", false, nil)
			if s := Summarize(items); s.Transfers != 0 {
				t.Fatalf("second plan: %d transfers, want 0: %+v", s.Transfers, items)
			}

			// a local edit that keeps the size is still picked up
			p := filepath.Join(local, "a.php")
			os.WriteFile(p, []byte("CONTENT a.php"), 0o644)
			future := time.Now().Add(time.Minute)
			os.Chtimes(p, future, future)
			items, _ = PlanSync(c, local, "/site", "up", false, nil)
			if s := Summarize(items); s.Transfers != 1 || items[0].Rel != "a.php" {
				t.Fatalf("after edit: %+v", items)
			}
		})
	}
}

func TestExists(t *testing.T) {
	fs := newMemFS()
	fs.put("/d/a.php", "x")
	c := memClient{fs}
	for p, want := range map[string]bool{"/d/a.php": true, "/d/A.php": false, "/d/b.php": false, "/d": true, "/": true} {
		if got, err := Exists(c, p); err != nil || got != want {
			t.Errorf("Exists(%q) = %v, %v; want %v", p, got, err, want)
		}
	}
}

func newTestEditor(t *testing.T, fs *memFS, site *Site) *Editor {
	t.Helper()
	t.Setenv("FTPORT_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir()) // the edit cache, not the user's
	ed, err := NewEditor()
	if err != nil {
		t.Fatal(err)
	}
	ed.Launch = func(string) error { return nil }
	ed.FindSite = func(string) (*Site, error) { return site, nil }
	ed.Dial = func(*Site, string) (Client, error) {
		atomic.AddInt32(&fs.dials, 1)
		return memClient{fs}, nil
	}
	return ed
}

// Opening a file must not overwrite a local copy that has changes of its own.
func TestEditOpenKeepsLocalChanges(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "server")
	site := &Site{ID: "x", RemotePath: "/www", LocalPath: t.TempDir()}
	ed := newTestEditor(t, fs, site)
	local := filepath.Join(site.LocalPath, "a.php")
	read := func() string { b, _ := os.ReadFile(local); return string(b) }

	os.WriteFile(local, []byte("mine"), 0o644)
	_, err := ed.Open("x", "/www/a.php", EditAsk)
	var ld *LocalDiffersError
	if !errors.As(err, &ld) || ld.Info.Local != local || ld.Info.LocalSize != 4 || ld.Info.RemoteSize != 6 {
		t.Fatalf("want LocalDiffersError, got %v", err)
	}
	if !strings.HasPrefix(err.Error(), "LOCAL_DIFFERS:{") {
		t.Fatalf("error text: %s", err)
	}
	if read() != "mine" {
		t.Fatal("local copy was overwritten")
	}

	if _, err := ed.Open("x", "/www/a.php", EditLocal); err != nil || read() != "mine" {
		t.Fatalf("EditLocal: %v, local=%q", err, read())
	}
	// the session knows the server has "server": reopening still asks
	if _, err := ed.Open("x", "/www/a.php", EditAsk); !errors.As(err, &ld) {
		t.Fatalf("reopen with unsaved local changes: %v", err)
	}
	if _, err := ed.Open("x", "/www/a.php", EditServer); err != nil || read() != "server" {
		t.Fatalf("EditServer: %v, local=%q", err, read())
	}
	// local equal to the server, or already uploaded by the session: no question
	fs.put("/www/a.php", "changed on the server")
	if _, err := ed.Open("x", "/www/a.php", EditAsk); err != nil || read() != "changed on the server" {
		t.Fatalf("refresh of a synced copy: %v, local=%q", err, read())
	}
}

// Saves that arrive while an upload is running must not start a second one in
// parallel, and the server must end up with the last save.
func TestEditUploadsInOrder(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www", LocalPath: t.TempDir()}
	ed := newTestEditor(t, fs, site)
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}

	var running, maxRunning int32
	started, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	fs.storeHook = func(string) {
		n := atomic.AddInt32(&running, 1)
		for {
			m := atomic.LoadInt32(&maxRunning)
			if n <= m || atomic.CompareAndSwapInt32(&maxRunning, m, n) {
				break
			}
		}
		first.Do(func() { close(started); <-release })
		// Store reads the data after the hook; give a parallel upload the
		// chance to overlap before we leave.
		time.Sleep(20 * time.Millisecond)
		atomic.AddInt32(&running, -1)
	}

	os.WriteFile(s.Local, []byte("v1"), 0o644)
	go ed.upload(s.Local)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first upload did not start")
	}
	os.WriteFile(s.Local, []byte("v2"), 0o644)
	done := make(chan struct{})
	go func() { ed.upload(s.Local); close(done) }()
	select {
	case <-done: // returns at once: the running upload will take v2
	case <-time.After(time.Second):
		t.Fatal("second upload waited for the first one")
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ss := ed.Sessions()
		if fs.get("/www/a.php") == "v2" && len(ss) == 1 && ss[0].State == "watching" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := fs.get("/www/a.php"); got != "v2" {
		t.Fatalf("server has %q, want v2", got)
	}
	if m := atomic.LoadInt32(&maxRunning); m != 1 {
		t.Fatalf("%d uploads ran in parallel", m)
	}
	ed.Close(s.ID)
}
