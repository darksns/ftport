package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A Mac file with a decomposed name ("café" from a zip or an HFS+ copy) is
// the server's composed "café": uploading it must replace that file, not put
// a second, identical-looking one next to it.
func TestUploadUnicodeTwin(t *testing.T) {
	nfd, nfc := "café", "café"
	local := t.TempDir()
	writeLocal(t, local, "up/"+nfd+".txt", "up/"+nfd+"/a.txt")
	fs := newMemFS()
	fs.put("/site/"+nfc+".txt", "old")
	fs.put("/site/"+nfc+"/a.txt", "old")
	c := memClient{fs}
	conf, err := UploadConflicts(c, []string{filepath.Join(local, "up", nfd+".txt")}, "/site")
	if err != nil || len(conf) != 1 {
		t.Fatalf("conflicts %v %v", conf, err)
	}
	if err := Upload(t.Context(), c, filepath.Join(local, "up"), "/", Opts{Policy: PolicyOverwrite}, nil); err != nil {
		t.Fatal(err)
	}
	// "up" became /up: upload its content into /site instead
	if err := Upload(t.Context(), c, filepath.Join(local, "up", nfd+".txt"), "/site", Opts{Policy: PolicyOverwrite}, nil); err != nil {
		t.Fatal(err)
	}
	if got := fs.get("/site/" + nfc + ".txt"); got != "x" {
		t.Errorf("composed file = %q", got)
	}
	if _, err := c.Stat("/site/" + nfd + ".txt"); err == nil {
		t.Error("decomposed duplicate created")
	}
	items, err := PlanUpload(c, filepath.Join(local, "up", nfd), "/site", Opts{Policy: PolicyOverwrite})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if strings.Contains(it.Remote, nfd) {
			t.Errorf("%s goes to %q", it.Action, it.Remote)
		}
	}
}

// hidingClient leaves dotfiles out of listings, like an FTP server whose
// LIST hides them and that refuses LIST -a.
type hidingClient struct{ memClient }

func (c hidingClient) List(dir string) ([]Entry, error) {
	all, err := c.memClient.List(dir)
	var out []Entry
	for _, e := range all {
		if !strings.HasPrefix(e.Name, ".") {
			out = append(out, e)
		}
	}
	return out, err
}

func TestUploadHiddenExisting(t *testing.T) {
	local := t.TempDir()
	writeLocal(t, local, ".htaccess")
	fs := newMemFS()
	fs.put("/site/.htaccess", "keep")
	fs.put("/site/index.php", "x")
	c := hidingClient{memClient{fs}}
	conf, err := UploadConflicts(c, []string{filepath.Join(local, ".htaccess")}, "/site")
	if err != nil || len(conf) != 1 {
		t.Fatalf("conflicts %v %v", conf, err)
	}
	if err := Upload(t.Context(), c, filepath.Join(local, ".htaccess"), "/site", Opts{Policy: PolicySkip}, nil); err != nil {
		t.Fatal(err)
	}
	if got := fs.get("/site/.htaccess"); got != "keep" {
		t.Errorf("skip existing replaced it: %q", got)
	}
}

// A download over a local script keeps it executable.
func TestDownloadKeepsLocalMode(t *testing.T) {
	local := t.TempDir()
	p := filepath.Join(local, "deploy.sh")
	if err := os.WriteFile(p, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	fs := newMemFS()
	fs.put("/site/deploy.sh", "new")
	if err := Download(t.Context(), memClient{fs}, "/site/deploy.sh", local, Opts{Policy: PolicyOverwrite}, nil); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v %v", st.Mode(), err)
	}
	if b, _ := os.ReadFile(p); string(b) != "new" {
		t.Errorf("content %q", b)
	}
}
