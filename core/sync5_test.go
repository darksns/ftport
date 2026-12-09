package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A folder renamed on the server changing only its case takes the new name
// locally: otherwise the next sync up puts the old one back (and, with
// deletions, deletes the server's folder first).
func TestSyncDownCaseRenameFolder(t *testing.T) {
	local := t.TempDir()
	if !caseInsensitive(local) {
		t.Skip("case-sensitive volume")
	}
	writeLocal(t, local, "Images/Sub/a.jpg", "Images/b.jpg")
	fs := newMemFS()
	fs.put("/site/images/sub/a.jpg", "x")
	fs.put("/site/images/b.jpg", "x")
	c := memClient{fs}
	// same content and size: only the names differ
	items, err := PlanSync(c, local, "/site", "down", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), c, items, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"", "images"} {
		names, _ := os.ReadDir(filepath.Join(local, d))
		for _, n := range names {
			if strings.EqualFold(n.Name(), "images") && n.Name() != "images" || strings.EqualFold(n.Name(), "sub") && n.Name() != "sub" {
				t.Errorf("local folder kept the old case: %s", n.Name())
			}
		}
	}
	up, err := PlanSync(c, local, "/site", "up", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range up {
		if it.Action != "upload" { // times differ: re-uploads are fine, renames back are not
			t.Errorf("sync up after the rename: %s %s", it.Action, it.Rel)
		}
	}
}

// Excluded files inside a folder that a sync deletes are not deleted with
// it: the folder stays, what is not excluded in it goes.
func TestSyncDeleteKeepsExcluded(t *testing.T) {
	local := t.TempDir()
	writeLocal(t, local, "index.php")
	fs := newMemFS()
	fs.put("/site/index.php", "x")
	fs.put("/site/app/.git/config", "git")
	fs.put("/site/app/keep.env", "secret")
	fs.put("/site/app/old.php", "old")
	fs.put("/site/app/sub/x.php", "x")
	fs.put("/site/app/.DS_Store", "junk")
	fs.put("/site/gone/.DS_Store", "junk")
	fs.put("/site/gone/y.php", "y")
	c := memClient{fs}
	ex := []string{".git", "*.env"}
	items, err := PlanSync(c, local, "/site", "up", true, ex)
	if err != nil {
		t.Fatal(err)
	}
	var dels []string
	for _, it := range items {
		if it.Action == "delete-remote" {
			dels = append(dels, it.Rel)
		}
	}
	want := "app/old.php app/sub/ gone/"
	if strings.Join(dels, " ") != want {
		t.Fatalf("deletes %v, want %s", dels, want)
	}
	if err := Run(t.Context(), c, items, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	if fs.get("/site/app/.git/config") != "git" || fs.get("/site/app/keep.env") != "secret" {
		t.Error("excluded files deleted")
	}
	if _, err := c.Stat("/site/gone"); err == nil {
		t.Error("folder with only junk kept")
	}

	// down: the same for local folders
	trashed := trashSpy(t)
	local2 := t.TempDir()
	writeLocal(t, local2, "index.php", "lib/.git/HEAD", "lib/a.php", "tmp/.DS_Store", "tmp/b.php")
	fs2 := newMemFS()
	fs2.put("/site/index.php", "x")
	items, err = PlanSync(memClient{fs2}, local2, "/site", "down", true, ex)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), memClient{fs2}, items, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range *trashed {
		r, _ := filepath.Rel(local2, p)
		got = append(got, filepath.ToSlash(r))
	}
	if strings.Join(got, " ") != "lib/a.php tmp" {
		t.Errorf("trashed %v", got)
	}
	if _, err := os.Stat(filepath.Join(local2, "lib/.git/HEAD")); err != nil {
		t.Error("excluded local file trashed")
	}
}

// A remote link to a file that does not exist is skipped, not downloaded
// (which failed at every sync), and protects the local file at its path.
func TestSyncBrokenRemoteLink(t *testing.T) {
	local := t.TempDir()
	writeLocal(t, local, "a.txt", "link.txt")
	fs := newMemFS()
	fs.put("/site/a.txt", "x")
	c := brokenLinkClient{memClient{fs}}
	items, err := PlanSync(c, local, "/site", "down", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Rel == "link.txt" {
			t.Errorf("planned %s %s", it.Action, it.Rel)
		}
	}
}

// brokenLinkClient lists a dangling link "link.txt" in /site.
type brokenLinkClient struct{ memClient }

func (c brokenLinkClient) List(dir string) ([]Entry, error) {
	out, err := c.memClient.List(dir)
	if err == nil && dir == "/site" {
		out = append(out, Entry{Name: "link.txt", Path: "/site/link.txt", IsLink: true, Size: 12})
	}
	return out, err
}

// Every Mac volume treats the composed and decomposed forms of a name as one
// file: a sync down must not download "perché" composed and then trash the
// same file under its decomposed name.
func TestSyncDownUnicodeForms(t *testing.T) {
	local := t.TempDir()
	trashed := trashSpy(t)
	nfd, nfc := "perché.txt", "perché.txt"
	writeLocal(t, local, nfd)
	fs := newMemFS()
	fs.put("/site/"+nfc, "x")
	c := memClient{fs}
	items, err := PlanSync(c, local, "/site", "down", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Action == "delete-local" {
			t.Errorf("planned %s %q", it.Action, it.Rel)
		}
		if it.Reason == "nome cambiato sul server" {
			t.Errorf("same name in another Unicode form taken for a rename: %q", it.Rel)
		}
	}
	if err := Run(t.Context(), c, items, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	if len(*trashed) != 0 {
		t.Errorf("trashed %v", *trashed)
	}
}
