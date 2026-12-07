package core

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

// Saving a remote file that is a symlink writes the file it points to and
// leaves the link in place (Capistrano-style shared/wp-config.php).
func TestEditWritesThroughSymlink(t *testing.T) {
	site := startSFTP(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	shared := filepath.Join(root, "shared", "conf.php")
	os.MkdirAll(filepath.Dir(shared), 0o755)
	os.WriteFile(shared, []byte("old"), 0o640)
	link := filepath.Join(root, "site", "conf.php")
	os.MkdirAll(filepath.Dir(link), 0o755)
	os.Symlink(shared, link)

	ed, err := NewEditor()
	if err != nil {
		t.Fatal(err)
	}
	ed.Launch = func(string) error { return nil }
	ed.FindSite = func(string) (*Site, error) { return site, nil }
	ed.Password = func(string) string { return "pw" }
	s, err := ed.Open(site.ID, link, EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(s.Local, []byte("new"), 0o600)
	ed.upload(s.Local)
	ed.Close(s.ID)
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v %v", fi.Mode(), err)
	}
	if got, _ := os.ReadFile(shared); string(got) != "new" {
		t.Fatalf("link target = %q, want the saved content", got)
	}
}

// A kept connection follows the site as saved now: protection added later
// applies at once, a new host needs a new connection.
func TestRefreshFollowsTheSite(t *testing.T) {
	fs := newMemFS()
	site := &Site{ID: "x", Host: "a.example"}
	c := newGuarded(memClient{fs}, site)
	if !Refresh(c, &Site{ID: "x", Host: "a.example", ReadOnly: true}) {
		t.Fatal("same server: the connection should be kept")
	}
	if err := c.Store("/a.txt", strings.NewReader("x")); err != ErrReadOnly {
		t.Fatalf("store on a site made read-only: %v", err)
	}
	if Refresh(c, &Site{ID: "x", Host: "b.example"}) {
		t.Fatal("another host: the connection must be replaced")
	}
	if Refresh(c, &Site{ID: "x", Host: "a.example", TrustedCert: "ff"}) {
		t.Fatal("another trusted certificate: the connection must be replaced")
	}
}

func actions(items []Item) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it.Action+" "+it.Rel)
	}
	return out
}

// Local symlinks are not synced and what sits at their path on the server
// is never deleted; nothing is downloaded over them either.
func TestSyncLeavesLocalLinksAlone(t *testing.T) {
	fs := newMemFS()
	fs.put("/site/config.php", "prod")
	fs.put("/site/uploads/a.jpg", "x")
	fs.put("/site/index.php", "x")
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "config.php"), []byte("dev"), 0o644)
	os.Mkdir(filepath.Join(other, "uploads"), 0o755)
	local := t.TempDir()
	os.Symlink(filepath.Join(other, "config.php"), filepath.Join(local, "config.php"))
	os.Symlink(filepath.Join(other, "uploads"), filepath.Join(local, "uploads"))
	os.WriteFile(filepath.Join(local, "index.php"), []byte("x"), 0o644)

	up, err := PlanSync(memClient{fs}, local, "/site", "up", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range actions(up) {
		if strings.Contains(a, "config.php") || strings.Contains(a, "uploads") {
			t.Fatalf("sync up touches a local link: %v", actions(up))
		}
	}
	down, err := PlanSync(memClient{fs}, local, "/site", "down", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range actions(down) {
		if strings.Contains(a, "config.php") || strings.Contains(a, "uploads") {
			t.Fatalf("sync down writes over a local link: %v", actions(down))
		}
	}
}

// A remote symlink to a folder is not followed, and the local folder at its
// path is not moved to the Trash.
func TestSyncLeavesRemoteLinkFoldersAlone(t *testing.T) {
	site := startSFTP(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeLocal(t, filepath.Join(root, "shared"), "a.txt")
	writeLocal(t, filepath.Join(root, "site"), "index.html")
	os.Symlink(filepath.Join(root, "shared"), filepath.Join(root, "site", "www"))
	local := t.TempDir()
	writeLocal(t, local, "index.html", "www/a.txt", "www/b.txt")
	c, err := dialSFTP(site, "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	items, err := PlanSync(c, local, filepath.Join(root, "site"), "down", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a := actions(items); len(a) != 0 {
		t.Fatalf("plan = %v, want nothing to do", a)
	}
}

// A local folder that is itself a symlink is walked, not taken as empty:
// with deletions that would empty the server.
func TestSyncFollowsLocalRootLink(t *testing.T) {
	fs := newMemFS()
	fs.put("/site/a.php", "x")
	real := t.TempDir()
	os.WriteFile(filepath.Join(real, "a.php"), []byte("x"), 0o644)
	link := filepath.Join(t.TempDir(), "proj")
	os.Symlink(real, link)
	items, err := PlanSync(memClient{fs}, link, "/site", "up", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(actions(items), "delete-remote a.php") {
		t.Fatalf("plan deletes a file that exists locally: %v", actions(items))
	}
	up, err := PlanUpload(memClient{fs}, link, "/dest", Opts{})
	if err != nil || !slices.ContainsFunc(up, func(it Item) bool { return it.Action == "upload" && it.Rel == "a.php" }) {
		t.Fatalf("upload of a linked folder: %v %v", actions(up), err)
	}
}

// Temporary and set-aside copies keep the extension last, so a leftover
// .php runs instead of showing its source, and are always excluded.
func TestSideNames(t *testing.T) {
	cases := map[string]string{"/w/wp-config.php": ".php", "/w/.htaccess": "", "/w/Makefile": "", "/w/a.tar.gz": ".gz"}
	for target, ext := range cases {
		n := sideName(target, "part")
		base := filepath.Base(n)
		if filepath.Dir(n) != "/w" || !strings.HasPrefix(base, ".") || !strings.HasSuffix(base, ext) || len(base) < 30 {
			t.Errorf("%s → %s", target, n)
		}
		if !excluded(base, nil) || !excluded(filepath.Base(sideName(target, "old")), nil) {
			t.Errorf("%s not excluded", base)
		}
	}
	if b := filepath.Base(sideName("/w/.htaccess", "old")); !strings.HasPrefix(b, ".htaccess.") {
		t.Errorf(".htaccess copy %s is not protected as .ht*", b)
	}
	for _, old := range []string{".a.php.1a2b3c.ftport.part", ".a.php.1a2b3c.ftport-old", "a.php.ftport-part"} {
		if !excluded(old, nil) {
			t.Errorf("leftover %s not excluded", old)
		}
	}
	if excluded("my.ftport-old-notes.txt", nil) {
		t.Error("a user file was excluded")
	}
}

// Re-importing from FileZilla keeps what was decided in FTPort.
func TestReimportKeepsLocalChoices(t *testing.T) {
	keyring.MockInit()
	t.Setenv("FTPORT_HOME", t.TempDir())
	im := []Imported{{Site: Site{Name: "a", Folder: "FileZilla", Host: "a.example", Protocol: ProtoFTPS, ImportedFrom: "filezilla:a", RemotePath: "/www"}}}
	if _, err := ApplyImport("filezilla", im, nil, nil); err != nil {
		t.Fatal(err)
	}
	st, _ := LoadStore()
	a, _ := st.Find("a")
	Update(func(st *Store) error {
		s, _ := st.Find(a.ID)
		s.Folder, s.LocalPath, s.DisableEPSV, s.BackupAsked, s.Notes = "Clienti", "/L", true, true, "mie note"
		return nil
	})
	im[0].Site.User = "nuovo"
	if _, err := ApplyImport("filezilla", im, nil, nil); err != nil {
		t.Fatal(err)
	}
	st, _ = LoadStore()
	s, _ := st.Find(a.ID)
	if s.Folder != "Clienti" || s.LocalPath != "/L" || !s.DisableEPSV || s.Notes != "mie note" || s.User != "nuovo" || len(st.Sites) != 1 {
		t.Fatalf("after re-import: %+v (%d sites)", *s, len(st.Sites))
	}
}
