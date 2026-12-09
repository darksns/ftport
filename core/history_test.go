package core

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestMain keeps every test away from the user's data: sites, history and
// the edit cache go to temporary folders.
func TestMain(m *testing.M) {
	home, _ := os.MkdirTemp("", "ftport-test-home")
	data, _ := os.MkdirTemp("", "ftport-test-data")
	os.Setenv("HOME", home)
	os.Setenv("FTPORT_HOME", data)
	code := m.Run()
	os.RemoveAll(home)
	os.RemoveAll(data)
	os.Exit(code)
}

func histSetup(t *testing.T) (*memFS, *Site, Client) {
	t.Helper()
	t.Setenv("FTPORT_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	fs := newMemFS()
	site := &Site{ID: "h1", Name: "prova", RemotePath: "/www", LocalPath: t.TempDir()}
	return fs, site, newGuarded(memClient{fs}, site)
}

func contents(t *testing.T, site *Site, remote string) []string {
	t.Helper()
	vs, err := HistoryVersions(site.ID, remote, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, v := range vs {
		if v.Deleted {
			out = append(out, v.Event+":<deleted>")
			continue
		}
		data, err := HistoryContent(site.ID, v.Rev, remote)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, v.Event+":"+string(data))
	}
	return out
}

func eq(a, b []string) bool { return strings.Join(a, "|") == strings.Join(b, "|") }

func TestHistoryTransfers(t *testing.T) {
	fs, site, c := histSetup(t)
	ctx := t.Context()
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a.php"), []byte("v1"), 0o644)
	if err := UploadInto(ctx, c, filepath.Join(src, "a.php"), "/www", Opts{Atomic: true}, nil); err != nil {
		t.Fatal(err)
	}
	fs.put("/www/a.php", "v2 dal server")
	if err := DownloadInto(ctx, c, "/www/a.php", t.TempDir(), Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	// the same content again: no new version
	if err := DownloadInto(ctx, c, "/www/a.php", t.TempDir(), Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, site, "/www/a.php"); !eq(got, []string{"download:v2 dal server", "upload:v1"}) {
		t.Fatalf("versions: %q", got)
	}
	d, err := HistoryDiff(site.ID, "/www/a.php", "")
	if err != nil {
		t.Fatal(err)
	}
	if d.Added != 1 || d.Removed != 1 || !strings.Contains(d.Text(), "-v1\n+v2 dal server\n") {
		t.Fatalf("diff: %+v\n%s", d, d.Text())
	}

	// a sync records its files as one commit, with deletions
	fs.put("/www/b.css", "b")
	fs.put("/www/sub/c.js", "c")
	local := t.TempDir()
	items, err := PlanSync(c, local, "/www", "down", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, c, items, Opts{History: HistSyncDown}, nil); err != nil {
		t.Fatal(err)
	}
	log, _ := HistoryLog(site.ID, "", 0)
	if len(log) != 3 || log[0].Event != HistSyncDown || len(log[0].Files) != 2 {
		t.Fatalf("log: %+v", log)
	}
	if err := RemoveAll(c, "/www/sub"); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, site, "/www/sub/c.js"); !eq(got, []string{"delete:<deleted>", "sync-down:c"}) {
		t.Fatalf("after delete: %q", got)
	}
	if log, _ := HistoryLog(site.ID, "/www/sub", 0); len(log) != 2 || log[0].Files[0] != (HistoryFile{"/www/sub/c.js", "deleted"}) {
		t.Fatalf("log under /www/sub: %+v", log)
	}

	// a rename moves the history
	if err := c.Rename("/www/b.css", "/www/style.css"); err != nil {
		t.Fatal(err)
	}
	RecordRename(c, "/www/b.css", "/www/style.css")
	if got := contents(t, site, "/www/style.css"); !eq(got, []string{"rename:b"}) {
		t.Fatalf("renamed: %q", got)
	}
	if got := contents(t, site, "/www/b.css"); !eq(got, []string{"rename:<deleted>", "sync-down:b"}) {
		t.Fatalf("old name: %q", got)
	}

	// restoring uploads the old content and records it
	if err := HistoryRestore(c, site, "/www/a.php", "HEAD~6"); err == nil {
		t.Fatal("restoring a version where the file does not exist must fail")
	}
	vs, _ := HistoryVersions(site.ID, "/www/a.php", 0)
	if err := HistoryRestore(c, site, "/www/a.php", vs[len(vs)-1].Rev); err != nil {
		t.Fatal(err)
	}
	if fs.get("/www/a.php") != "v1" {
		t.Fatalf("server has %q", fs.get("/www/a.php"))
	}
	if got := contents(t, site, "/www/a.php"); got[0] != "restore:v1" {
		t.Fatalf("after restore: %q", got)
	}
	p, err := HistorySnapshot(site.ID, "/www/a.php", vs[0].Rev)
	if b, _ := os.ReadFile(p); err != nil || string(b) != "v2 dal server" {
		t.Fatalf("snapshot %s: %v %q", p, err, b)
	}
}

// A download into the site's local folder keeps the local copy it replaces,
// when it has changes the history does not have.
func TestHistoryKeepsReplacedLocalCopy(t *testing.T) {
	fs, site, c := histSetup(t)
	fs.put("/www/a.php", "server")
	local := filepath.Join(site.LocalPath, "a.php")
	os.WriteFile(local, []byte("lavoro locale mai caricato"), 0o644)
	items, err := PlanSync(c, site.LocalPath, "/www", "down", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), c, items, Opts{History: HistSyncDown}, nil); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, site, "/www/a.php"); !eq(got, []string{"sync-down:server", "local:lavoro locale mai caricato"}) {
		t.Fatalf("versions: %q", got)
	}
	// a file of the same name in another folder is not this site's copy
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "a.php"), []byte("altro progetto"), 0o644)
	fs.put("/www/a.php", "server 2")
	if err := DownloadInto(t.Context(), c, "/www/a.php", other, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, site, "/www/a.php"); !eq(got, []string{"download:server 2", "sync-down:server", "local:lavoro locale mai caricato"}) {
		t.Fatalf("versions: %q", got)
	}
}

func TestHistoryEditor(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www", LocalPath: t.TempDir()}
	ed := newTestEditor(t, fs, site)
	local := filepath.Join(site.LocalPath, "a.php")
	os.WriteFile(local, []byte("mine"), 0o644)
	s, err := ed.Open("x", "/www/a.php", EditServer)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(s.Local, []byte("v1"), 0o644)
	ed.upload(s.Local)
	if fs.get("/www/a.php") != "v1" {
		t.Fatal("not uploaded")
	}
	if got := contents(t, site, "/www/a.php"); !eq(got, []string{"edit:v1", "open:v0", "local:mine"}) {
		t.Fatalf("versions: %q", got)
	}
	ed.Close(s.ID)
}

func TestHistoryFilters(t *testing.T) {
	fs, site, c := histSetup(t)
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "logo.PNG"), []byte("png"), 0o644)
	os.WriteFile(filepath.Join(src, "big.txt"), bytes.Repeat([]byte("x"), 2<<20), 0o644)
	os.WriteFile(filepath.Join(src, "ok.txt"), []byte("ok"), 0o644)
	set := LoadSettings()
	set.HistoryMaxMB = 1
	SaveSettings(set)
	if err := UploadInto(t.Context(), c, src, "/www", Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	dir := "/www/" + filepath.Base(src)
	for name, want := range map[string]int{"logo.PNG": 0, "big.txt": 0, "ok.txt": 1} {
		if vs, _ := HistoryVersions(site.ID, dir+"/"+name, 0); len(vs) != want {
			t.Errorf("%s: %d versions, want %d", name, len(vs), want)
		}
	}

	// off for the site, or for every site
	site.NoHistory = true
	c = newGuarded(memClient{fs}, site)
	os.WriteFile(filepath.Join(src, "ok.txt"), []byte("ok 2"), 0o644)
	UploadInto(t.Context(), c, filepath.Join(src, "ok.txt"), dir, Opts{}, nil)
	site.NoHistory = false
	set.History = false
	SaveSettings(set)
	c = newGuarded(memClient{fs}, site)
	os.WriteFile(filepath.Join(src, "ok.txt"), []byte("ok 3"), 0o644)
	UploadInto(t.Context(), c, filepath.Join(src, "ok.txt"), dir, Opts{}, nil)
	if vs, _ := HistoryVersions(site.ID, dir+"/ok.txt", 0); len(vs) != 1 {
		t.Fatalf("history off: %d versions", len(vs))
	}
	if _, err := HistoryDir("../x"); err == nil {
		t.Fatal("a site id with a path must be refused")
	}
}

// Saves of several files at once (parallel transfers, the editor) must all
// end up in the history.
func TestHistoryConcurrentCommits(t *testing.T) {
	_, site, _ := histSetup(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			RecordFile(site, HistEdit, "/www/f"+string(rune('a'+i))+".txt", []byte{byte(i)})
		}(i)
	}
	wg.Wait()
	log, err := HistoryLog(site.ID, "", 0)
	if err != nil || len(log) != 20 {
		t.Fatalf("%d commits, %v", len(log), err)
	}
	for i := 0; i < 20; i++ {
		if vs, _ := HistoryVersions(site.ID, "/www/f"+string(rune('a'+i))+".txt", 0); len(vs) != 1 {
			t.Fatalf("file %d lost", i)
		}
	}
}

func TestHistoryNoRepo(t *testing.T) {
	t.Setenv("FTPORT_HOME", t.TempDir())
	if vs, err := HistoryVersions("nuovo", "/a", 0); err != nil || len(vs) != 0 {
		t.Fatalf("%v %v", vs, err)
	}
	if _, err := HistoryContent("nuovo", "", "/a"); !errors.Is(err, errNoHistory) {
		t.Fatalf("%v", err)
	}
}

func TestUnifiedDiff(t *testing.T) {
	a := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"
	b := "1\n2\nTRE\n4\n5\n6\n7\n8\n9\n10\nundici\n"
	lines, add, del := unified(a, b, 2)
	var sb strings.Builder
	for _, l := range lines {
		sb.WriteString(l.Kind + l.Text + "\n")
	}
	want := "@@@ -1,5 +1,5 @@\n 1\n 2\n-3\n+TRE\n 4\n 5\n@@@ -9,2 +9,3 @@\n 9\n 10\n+undici\n"
	if add != 2 || del != 1 || sb.String() != want {
		t.Fatalf("add %d del %d\n%s", add, del, sb.String())
	}
}

// .DS_Store stays out of the history like the other files a transfer skips,
// and two files with the same name in different folders get separate
// read-only copies.
func TestHistoryExcludesAndSnapshots(t *testing.T) {
	_, site, _ := histSetup(t)
	if LoadSettings().historyKeeps(".DS_Store", 10) {
		t.Fatal(".DS_Store must not be recorded")
	}
	RecordFile(site, HistUpload, "/www/a/index.php", []byte("a"))
	RecordFile(site, HistUpload, "/www/b/index.php", []byte("b"))
	pa, err := HistorySnapshot(site.ID, "/www/a/index.php", "")
	if err != nil {
		t.Fatal(err)
	}
	pb, err := HistorySnapshot(site.ID, "/www/b/index.php", "")
	if err != nil {
		t.Fatal(err)
	}
	da, _ := os.ReadFile(pa)
	db, _ := os.ReadFile(pb)
	if pa == pb || string(da) != "a" || string(db) != "b" {
		t.Fatalf("snapshots %s=%q %s=%q", pa, da, pb, db)
	}
	if _, err := HistorySnapshot(site.ID, "/www/../../etc/passwd", ""); err == nil {
		t.Fatal("a path outside the history must fail")
	}
}
