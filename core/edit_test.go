package core

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEditLocalPath(t *testing.T) {
	cache := func(r string) string { return filepath.Join(editCacheDir(), "x", filepath.FromSlash(r)) }
	cases := []struct {
		site   Site
		remote string
		want   string
		keep   bool
	}{
		{Site{ID: "x"}, "/www/a.php", cache("/www/a.php"), false},
		{Site{ID: "x", LocalPath: "/L"}, "/www/a.php", "/L/www/a.php", true},
		{Site{ID: "x", LocalPath: "/L", RemotePath: "/www"}, "/www/wp/a.php", "/L/wp/a.php", true},
		{Site{ID: "x", LocalPath: "/L", RemotePath: "/www/"}, "/www/a.php", "/L/a.php", true},
		{Site{ID: "x", LocalPath: "/L", RemotePath: "/www"}, "/other/a.php", cache("/other/a.php"), false},
		{Site{ID: "x", LocalPath: "/L", RemotePath: "/www"}, "/wwwx/a.php", cache("/wwwx/a.php"), false},
		{Site{ID: "x", LocalPath: "/L", RemotePath: "/www"}, "/www/../etc/a", cache("/www/../etc/a"), false},
		{Site{ID: "x"}, "../../../../../.zshrc", cache("/.zshrc"), false},               // typed relative path: stays in the cache
		{Site{ID: "x", LocalPath: "rel/dir"}, "/www/a.php", cache("/www/a.php"), false}, // relative local folder: not used
		{Site{ID: "x", LocalPath: "~/L"}, "/a.php", filepath.Join(os.Getenv("HOME"), "L", "a.php"), true},
	}
	for _, c := range cases {
		got, keep := editLocalPath(&c.site, c.remote)
		if got != c.want || keep != c.keep {
			t.Errorf("%+v %q = %q,%v want %q,%v", c.site, c.remote, got, keep, c.want, c.keep)
		}
	}
}

// Needs the test SFTP server: FTPORT_TEST_SITE=<site ref> FTPORT_TEST_FILE=<remote path>
func TestEditUploadsOnSave(t *testing.T) {
	site, file := os.Getenv("FTPORT_TEST_SITE"), os.Getenv("FTPORT_TEST_FILE")
	if site == "" {
		t.Skip("no test server")
	}
	ed, _ := NewEditor()
	ed.Launch = func(string) error { return nil }
	s, err := ed.Open(site, file, EditServer)
	if err != nil {
		t.Fatal(err)
	}
	// atomic save like VS Code / vim: write temp then rename
	tmp := filepath.Join(filepath.Dir(s.Local), ".tmp-save")
	os.WriteFile(tmp, []byte("modificato\n"), 0o600)
	os.Rename(tmp, s.Local)
	time.Sleep(1500 * time.Millisecond)
	st, err := LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := st.Find(site)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Connect(ref, os.Getenv("FTPORT_PASSWORD"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var b bytes.Buffer
	c.Retrieve(file, &b)
	if b.String() != "modificato\n" {
		t.Fatalf("remote = %q", b.String())
	}
	// in-place save
	os.WriteFile(s.Local, []byte("seconda\n"), 0o600)
	time.Sleep(1500 * time.Millisecond)
	b.Reset()
	c.Retrieve(file, &b)
	if b.String() != "seconda\n" || ed.Sessions()[0].Uploads != 2 {
		t.Fatalf("remote = %q uploads=%d", b.String(), ed.Sessions()[0].Uploads)
	}
	ed.Close(s.ID)
}
