package core

import (
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// A file never takes the place of a folder: not with an upload, not with a
// write, not through replaceAside on servers that refuse to rename over an
// existing name (the folder used to be moved aside, or deleted if empty).
func TestFileNeverReplacesFolderSFTP(t *testing.T) {
	site := startSFTP(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeLocal(t, filepath.Join(root, "public_html"), "index.php")
	os.Mkdir(filepath.Join(root, "uploads"), 0o755)
	c, err := dialSFTP(site, "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	g := newGuarded(c, &Site{NoDelete: true})
	for _, name := range []string{"public_html", "uploads"} {
		target := filepath.Join(root, name)
		ex, _ := Lstat(g, target)
		err := StoreFile(g, target, strings.NewReader("x"), true, &ex)
		if !errors.Is(err, ErrIsDir) {
			t.Errorf("%s: write over a folder: %v", name, err)
		}
		// without knowing what is there (existing nil), the rename fails and
		// replaceAside must not move the folder aside either
		err = StoreFile(g, target, strings.NewReader("x"), true, nil)
		if err == nil {
			t.Errorf("%s: blind write over a folder succeeded", name)
		}
		if st, err := os.Stat(target); err != nil || !st.IsDir() {
			t.Errorf("%s is no longer a folder: %v", name, err)
		}
	}
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if isSideName(e.Name()) {
			t.Errorf("left behind: %s", e.Name())
		}
	}
	// put of a file called like a remote folder
	f := filepath.Join(t.TempDir(), "public_html")
	os.WriteFile(f, []byte("oops"), 0o644)
	if err := Upload(t.Context(), g, f, root, Opts{Policy: PolicyOverwrite, Atomic: true}, nil); !errors.Is(err, ErrIsDir) {
		t.Errorf("upload of a file over a folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "public_html", "index.php")); err != nil {
		t.Errorf("folder content lost: %v", err)
	}
}

// failingList fails the listing of one folder with a transient error.
type failingList struct {
	memClient
	dir string
}

func (c failingList) List(dir string) ([]Entry, error) {
	if path.Clean(dir) == c.dir {
		return nil, errors.New("425 Can't open data connection")
	}
	return c.memClient.List(dir)
}

// A listing that fails is not an empty folder: "skip existing" must not
// overwrite, and the conflict check must fail instead of reporting none.
func TestListErrorIsNotEmptyFolder(t *testing.T) {
	fs := newMemFS()
	fs.put("/site/wp/wp-config.php", "SERVER")
	local := filepath.Join(t.TempDir(), "wp")
	writeLocal(t, local, "wp-config.php")
	err := Upload(t.Context(), failingList{memClient{fs}, "/site/wp"}, local, "/site", Opts{Policy: PolicySkip, Atomic: true}, nil)
	if err == nil || fs.get("/site/wp/wp-config.php") != "SERVER" {
		t.Errorf("err=%v content=%q", err, fs.get("/site/wp/wp-config.php"))
	}
	if got, err := UploadConflicts(failingList{memClient{fs}, "/site"}, []string{local}, "/site"); err == nil {
		t.Errorf("conflicts=%v without error", got)
	}
	// a folder that does not exist has no conflicts and plans fine
	if got, err := UploadConflicts(memClient{fs}, []string{local}, "/site/new"); err != nil || len(got) != 0 {
		t.Errorf("missing folder: %v %v", got, err)
	}
	if _, err := PlanUpload(memClient{fs}, local, "/site/new/wp", Opts{}); err != nil {
		t.Errorf("plan into a missing folder: %v", err)
	}
}

// A queued upload whose folder disappeared recreates it instead of writing
// every file to one file called like the folder.
func TestUploadIntoMissingFolder(t *testing.T) {
	fs := newMemFS()
	fs.put("/site/index.php", "x")
	c := memClient{fs}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.php"), []byte("AAA"), 0o644)
	os.WriteFile(filepath.Join(dir, "b.php"), []byte("BBB"), 0o644)
	for _, f := range []string{"a.php", "b.php"} {
		if err := UploadInto(t.Context(), c, filepath.Join(dir, f), "/site/gone", Opts{Policy: PolicyOverwrite, Atomic: true}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if e, err := c.Stat("/site/gone"); err != nil || !e.IsDir || fs.get("/site/gone/a.php") != "AAA" || fs.get("/site/gone/b.php") != "BBB" {
		t.Errorf("gone: %+v %v a=%q b=%q", e, err, fs.get("/site/gone/a.php"), fs.get("/site/gone/b.php"))
	}
}

// halfRetrieve writes a file in two halves and runs between() in between.
type halfRetrieve struct {
	memClient
	between func()
}

func (c halfRetrieve) Retrieve(p string, w io.Writer) error {
	data := []byte(c.fs.get(path.Clean(p)))
	h := len(data) / 2
	if _, err := w.Write(data[:h]); err != nil {
		return err
	}
	c.between()
	_, err := w.Write(data[h:])
	return err
}

// Two downloads of files with the same name into one folder (production and
// staging) each use their own temporary file.
func TestConcurrentDownloadsOwnTemp(t *testing.T) {
	dir := t.TempDir()
	a, b := newMemFS(), newMemFS()
	a.put("/www/index.php", "AAAAAAAAAA")
	b.put("/www/index.php", "BBBBBBBBBB")
	var errB error
	ca := halfRetrieve{memClient{a}, func() {
		errB = DownloadInto(t.Context(), memClient{b}, "/www/index.php", dir, Opts{Policy: PolicyOverwrite}, nil)
	}}
	errA := DownloadInto(t.Context(), ca, "/www/index.php", dir, Opts{Policy: PolicyOverwrite}, nil)
	got, _ := os.ReadFile(filepath.Join(dir, "index.php"))
	if errA != nil || errB != nil || string(got) != "AAAAAAAAAA" {
		t.Errorf("A=%v B=%v file=%q", errA, errB, got)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("left behind: %v", ents)
	}
}

// Files with names close to the 255-byte limit still download and upload:
// the temporary names are shortened to fit.
func TestLongNames(t *testing.T) {
	name := strings.Repeat("à", 120) + ".php" // 244 bytes
	fs := newMemFS()
	fs.put("/www/"+name, "old")
	dir := t.TempDir()
	if err := DownloadInto(t.Context(), memClient{fs}, "/www/"+name, dir, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := UploadInto(t.Context(), memClient{fs}, filepath.Join(dir, name), "/www", Opts{Policy: PolicyOverwrite, Atomic: true}, nil); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"part", "old"} {
		s := sideBase(name, kind)
		if len(s) > maxName || !isSideName(s) || !strings.HasSuffix(s, ".php") || !strings.HasPrefix(s, ".à") {
			t.Errorf("%s: %q (%d bytes)", kind, s, len(s))
		}
	}
}
