package core

import (
	"strings"
	"testing"
)

// Paths go-git refuses to look up (a ".git" folder, the "Icon\r" files of
// macOS) have a history like any other file: versions, contents, diffs,
// restores, deletions and renames.
func TestHistoryUnsafeNames(t *testing.T) {
	fs, site, c := histSetup(t)
	var failed []error
	OnHistoryError = func(err error) { failed = append(failed, err) }
	defer func() { OnHistoryError = nil }()

	for _, p := range []string{"/www/.git/config", "/www/Icon\r", "/www/sub/.GIT/HEAD", "/www/git~1/x"} {
		RecordFile(site, HistUpload, p, []byte("one\n"))
		RecordFile(site, HistUpload, p, []byte("two\n"))
		if got := contents(t, site, p); !eq(got, []string{"upload:two\n", "upload:one\n"}) {
			t.Fatalf("%q: versions %q", p, got)
		}
		d, err := HistoryDiff(site.ID, p, "")
		if err != nil || d.Added != 1 || d.Removed != 1 {
			t.Fatalf("%q: diff %+v %v", p, d, err)
		}
		log, err := HistoryLog(site.ID, p, 1)
		if err != nil || len(log) != 1 || len(log[0].Files) != 1 || log[0].Files[0] != (HistoryFile{p, "modified"}) {
			t.Fatalf("%q: log %+v %v", p, log, err)
		}
	}

	// restore
	fs.put("/www/Icon\r", "changed")
	vs, _ := HistoryVersions(site.ID, "/www/Icon\r", 0)
	if err := HistoryRestore(c, site, "/www/Icon\r", vs[len(vs)-1].Rev); err != nil {
		t.Fatal(err)
	}
	if fs.get("/www/Icon\r") != "one\n" {
		t.Fatalf("restored %q", fs.get("/www/Icon\r"))
	}
	if p, err := HistorySnapshot(site.ID, "/www/.git/config", ""); err != nil || readFile(p) != "two\n" {
		t.Fatalf("snapshot %s: %v", p, err)
	}

	// a deleted folder records the deletion of the files inside it
	fs.put("/www/sub/.GIT/HEAD", "two\n")
	if err := RemoveAll(c, "/www/sub"); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, site, "/www/sub/.GIT/HEAD"); !eq(got, []string{"delete:<deleted>", "upload:two\n", "upload:one\n"}) {
		t.Fatalf("after delete: %q", got)
	}

	// a rename moves the history
	if err := c.Rename("/www/Icon\r", "/www/Icon2\r"); err != nil {
		t.Fatal(err)
	}
	RecordRename(c, "/www/Icon\r", "/www/Icon2\r")
	if got := contents(t, site, "/www/Icon2\r"); !eq(got, []string{"rename:one\n"}) {
		t.Fatalf("renamed: %q", got)
	}
	log, _ := HistoryLog(site.ID, "", 1)
	if len(log) != 1 || len(log[0].Files) != 2 || log[0].Files[0].Path != "/www/Icon2\r" || log[0].Files[1].Path != "/www/Icon\r" {
		t.Fatalf("rename log: %+v", log)
	}
	if strings.Contains(log[0].Summary, "\r") {
		t.Fatalf("summary with a raw control character: %q", log[0].Summary)
	}
	if len(failed) != 0 {
		t.Fatalf("history errors: %v", failed)
	}
}

// A file name with a line break cannot add lines of its own to the commit
// message, such as a fake event.
func TestHistoryMessageLineBreak(t *testing.T) {
	_, site, _ := histSetup(t)
	p := "/www/a\nFTPort-Event: restore\nD /www/b.php"
	RecordFile(site, HistUpload, p, []byte("x"))
	log, err := HistoryLog(site.ID, "", 0)
	if err != nil || len(log) != 1 || log[0].Event != HistUpload || len(log[0].Files) != 1 || log[0].Files[0] != (HistoryFile{p, "added"}) {
		t.Fatalf("log: %+v %v", log, err)
	}
	if got := contents(t, site, p); !eq(got, []string{"upload:x"}) {
		t.Fatalf("versions: %q", got)
	}
}

// With no version given, the diff shows the latest version of the file
// against the one before it, even when other files were recorded after it.
func TestHistoryDiffLatestVersion(t *testing.T) {
	_, site, _ := histSetup(t)
	RecordFile(site, HistUpload, "/www/a.php", []byte("one\n"))
	RecordFile(site, HistEdit, "/www/a.php", []byte("two\n"))
	RecordFile(site, HistUpload, "/www/b.php", []byte("b\n"))
	RecordFile(site, HistUpload, "/www/c.php", []byte("c\n"))
	vs, err := HistoryVersions(site.ID, "/www/a.php", 0)
	if err != nil || len(vs) != 2 {
		t.Fatalf("versions %+v %v", vs, err)
	}
	for _, rev := range []string{"", "HEAD", "HEAD~1", vs[0].Rev} {
		d, err := HistoryDiff(site.ID, "/www/a.php", rev)
		if err != nil {
			t.Fatalf("rev %q: %v", rev, err)
		}
		if d.Rev != vs[0].Rev || d.Prev == "" || d.Added != 1 || d.Removed != 1 || !strings.Contains(d.Text(), "-one\n+two\n") {
			t.Fatalf("rev %q: %+v\n%s", rev, d, d.Text())
		}
	}
	// the first version is all new
	d, err := HistoryDiff(site.ID, "/www/a.php", vs[1].Rev)
	if err != nil || d.Rev != vs[1].Rev || d.Prev != "" || d.Added != 1 || d.Removed != 0 {
		t.Fatalf("first version: %+v %v", d, err)
	}
	// a version before the file existed, or a file never recorded
	if _, err := HistoryDiff(site.ID, "/www/b.php", vs[0].Rev); err == nil {
		t.Fatal("diff of b.php before it was recorded")
	}
	if _, err := HistoryDiff(site.ID, "/www/never.php", ""); err == nil {
		t.Fatal("diff of a file never recorded")
	}
}
