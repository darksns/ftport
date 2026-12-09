package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func trashSpy(t *testing.T) *[]string {
	var trashed []string
	old := trashLocal
	trashLocal = func(p string) error { trashed = append(trashed, p); return os.RemoveAll(p) }
	t.Cleanup(func() { trashLocal = old })
	return &trashed
}

// After a rename on the server that only changes the case, a sync down with
// deletions on a case-insensitive Mac volume updates the local copy (taking
// the new name) instead of downloading into it and then trashing it.
func TestSyncDownCaseRename(t *testing.T) {
	local := t.TempDir()
	if !caseInsensitive(local) {
		t.Skip("case-sensitive volume")
	}
	trashed := trashSpy(t)
	writeLocal(t, local, "Logo.PNG", "Images/a.jpg", "Images/old.jpg")
	fs := newMemFS()
	fs.put("/site/logo.png", "new logo")
	fs.put("/site/images/a.jpg", "new a")
	c := memClient{fs}
	items, err := PlanSync(c, local, "/site", "down", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), c, items, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"logo.png": "new logo", "images/a.jpg": "new a"} {
		if got, err := os.ReadFile(filepath.Join(local, f)); err != nil || string(got) != want {
			t.Errorf("%s: %q %v", f, got, err)
		}
	}
	if len(*trashed) != 1 || filepath.Base((*trashed)[0]) != "old.jpg" {
		t.Errorf("trashed %v, want only Images/old.jpg", *trashed)
	}
	names, _ := os.ReadDir(local)
	for _, n := range names {
		if strings.EqualFold(n.Name(), "logo.png") && n.Name() != "logo.png" {
			t.Errorf("local name kept the old case: %s", n.Name())
		}
	}
	// nothing left to do
	items, err = PlanSync(c, local, "/site", "down", true, nil)
	if err != nil || len(items) != 0 {
		t.Errorf("second plan: %v %v", items, err)
	}
	// two server files that would be one on this Mac
	fs.put("/site/LOGO.png", "other")
	if _, err := PlanSync(c, local, "/site", "down", false, nil); err == nil {
		t.Error("logo.png and LOGO.png planned into one local file")
	}
}

// A path that is a file on one side and a folder on the other stops the
// plan: copying would replace a folder with a file and the deletion would
// then remove what was just copied.
func TestSyncTypeClash(t *testing.T) {
	for _, del := range []bool{false, true} {
		local := t.TempDir()
		writeLocal(t, local, "index.php", "config", "uploads/a.jpg")
		fs := newMemFS()
		fs.put("/site/index.php", "x")
		fs.put("/site/config/db.php", "secret")
		c := memClient{fs}
		if _, err := PlanSync(c, local, "/site", "up", del, nil); err == nil || !strings.Contains(err.Error(), "config") {
			t.Errorf("up del=%v: %v", del, err)
		}
		fs2 := newMemFS()
		fs2.put("/site/uploads", "a file")
		if _, err := PlanSync(memClient{fs2}, local, "/site", "down", del, nil); err == nil || !strings.Contains(err.Error(), "uploads") {
			t.Errorf("down del=%v: %v", del, err)
		}
	}
}

// A symlink to a file on the server is compared by the file it points to:
// an unchanged one is not copied again at every sync.
func TestSyncRemoteFileLink(t *testing.T) {
	site := startSFTP(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeLocal(t, filepath.Join(root, "shared"), ".env")
	os.WriteFile(filepath.Join(root, "shared", ".env"), []byte("DB_PASSWORD=secret-value-here"), 0o600)
	os.Mkdir(filepath.Join(root, "site"), 0o755)
	os.Symlink("../shared/.env", filepath.Join(root, "site", ".env"))
	c, err := dialSFTP(site, "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	local := t.TempDir()
	items, err := PlanSync(c, local, filepath.Join(root, "site"), "down", false, nil)
	if err != nil || len(items) != 1 || items[0].Size != 29 {
		t.Fatalf("first plan: %+v %v", items, err)
	}
	if err := Run(t.Context(), c, items, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"down", "up"} {
		if items, err := PlanSync(c, local, filepath.Join(root, "site"), dir, false, nil); err != nil || len(items) != 0 {
			t.Errorf("%s again: %+v %v", dir, items, err)
		}
	}
}
