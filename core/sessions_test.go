package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Production and staging of one project share the local folder: the same
// file opened from the second site must not join the first one's session,
// whose saves go to the first site.
func TestEditSessionNotSharedBetweenSites(t *testing.T) {
	t.Setenv("FTPORT_HOME", t.TempDir())
	proj := t.TempDir()
	prod, stag := newMemFS(), newMemFS()
	prod.put("/www/conf.php", "PROD")
	stag.put("/www/conf.php", "STAGING")
	sites := map[string]*Site{
		"prod": {ID: "prod", Name: "prod", RemotePath: "/www", LocalPath: proj},
		"stag": {ID: "stag", Name: "stag", RemotePath: "/www", LocalPath: proj},
	}
	ed, err := NewEditor()
	if err != nil {
		t.Fatal(err)
	}
	ed.Launch = func(string) error { return nil }
	ed.FindSite = func(id string) (*Site, error) { return sites[id], nil }
	ed.Dial = func(s *Site, _ string) (Client, error) {
		if s.ID == "prod" {
			return memClient{prod}, nil
		}
		return memClient{stag}, nil
	}
	a, err := ed.Open("prod", "/www/conf.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ed.Open("stag", "/www/conf.php", EditAsk); err == nil || !strings.Contains(err.Error(), "già aperta") {
		t.Fatalf("second site joined the session: %v", err)
	}
	if _, err := ed.Open("prod", "/www/conf.php", EditAsk); err != nil {
		t.Fatalf("reopening from the same site: %v", err)
	}
	os.WriteFile(a.Local, []byte("PROD edited"), 0o644)
	ed.upload(a.Local)
	if prod.get("/www/conf.php") != "PROD edited" || stag.get("/www/conf.php") != "STAGING" {
		t.Fatalf("prod=%q staging=%q", prod.get("/www/conf.php"), stag.get("/www/conf.php"))
	}
	ed.Close(a.ID)
	if _, err := ed.Open("stag", "/www/conf.php", EditServer); err != nil {
		t.Fatalf("after closing, the other site can open it: %v", err)
	}
}

// Files queued for a download folder that does not exist yet land inside it.
func TestDownloadIntoMissingFolder(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "A")
	fs.put("/www/b.php", "B")
	dir := filepath.Join(t.TempDir(), "nuova")
	for _, r := range []string{"/www/a.php", "/www/b.php"} {
		if err := DownloadInto(context.Background(), memClient{fs}, r, dir, Opts{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{"a.php": "A", "b.php": "B"} {
		if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
}
