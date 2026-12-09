package core

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/ssh"
	"golang.org/x/text/unicode/norm"
)

// ciClient is a server that does not tell case apart (IIS): Stat finds
// "logo.png" when the folder holds "Logo.png".
type ciClient struct{ memClient }

func (c ciClient) Stat(p string) (Entry, error) {
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	for q, f := range c.fs.files {
		if strings.EqualFold(q, path.Clean(p)) {
			return c.entry(q, f), nil
		}
	}
	return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound)
}

// A sync up with deletions to a server that ignores case must not upload
// "logo.png" and then delete "Logo.png", the same file there: the server's
// name is used, and deletions run before uploads anyway.
func TestSyncUpServerNames(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/Logo.png", "old")
	fs.put("/www/old.txt", "x")
	local := t.TempDir()
	os.WriteFile(filepath.Join(local, "logo.png"), []byte("new logo"), 0o644)
	items, err := PlanSync(ciClient{memClient{fs}}, local, "/www", "up", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Action != "delete-remote" || items[0].Remote != "/www/old.txt" ||
		items[1].Action != "upload" || items[1].Remote != "/www/Logo.png" || items[1].exists == nil {
		t.Fatalf("plan: %+v", items)
	}
	// on a server that tells case apart they are two files
	items, err = PlanSync(memClient{fs}, local, "/www", "up", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Action != "delete-remote" || items[1].Action != "delete-remote" || items[2].Remote != "/www/logo.png" {
		t.Fatalf("plan on a case-sensitive server: %+v", items)
	}

	// a name decomposed on the Mac is the server's composed one
	fs = newMemFS()
	nfc := norm.NFC.String("città/perché.txt")
	fs.put("/www/"+nfc, "abc")
	local = t.TempDir()
	os.MkdirAll(filepath.Join(local, norm.NFD.String("città")), 0o755)
	os.WriteFile(filepath.Join(local, norm.NFD.String("città/perché.txt")), []byte("abcd"), 0o644)
	items, err = PlanSync(memClient{fs}, local, "/www", "up", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Action != "upload" || items[0].Remote != "/www/"+nfc {
		t.Fatalf("plan with decomposed names: %+v", items)
	}
}

// Uploading "Logo.PNG" next to "logo.png" on a server that ignores case is a
// conflict, and "skip existing" skips it.
func TestUploadCaseTwin(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/logo.png", "server")
	local := filepath.Join(t.TempDir(), "Logo.PNG")
	os.WriteFile(local, []byte("mine"), 0o644)
	ci := ciClient{memClient{fs}}
	if got, err := UploadConflicts(ci, []string{local}, "/www"); err != nil || len(got) != 1 {
		t.Fatalf("conflicts on a case-insensitive server: %v %v", got, err)
	}
	if got, err := UploadConflicts(memClient{fs}, []string{local}, "/www"); err != nil || len(got) != 0 {
		t.Fatalf("conflicts on a case-sensitive server: %v %v", got, err)
	}
	if err := UploadInto(t.Context(), ci, local, "/www", Opts{Policy: PolicySkip, Atomic: true}, nil); err != nil {
		t.Fatal(err)
	}
	if fs.get("/www/logo.png") != "server" || fs.get("/www/Logo.PNG") != "" {
		t.Fatal("skip existing overwrote the file")
	}
}

// A rename on the server that only changes the case is taken by the local
// copy even when the content is the same.
func TestSyncDownCaseOnlyRename(t *testing.T) {
	local := t.TempDir()
	if !caseInsensitive(local) {
		t.Skip("needs a case-insensitive volume")
	}
	fs := newMemFS()
	fs.put("/www/logo.png", "same")
	mod := fs.files["/www/logo.png"].mod
	lp := filepath.Join(local, "Logo.png")
	os.WriteFile(lp, []byte("same"), 0o644)
	os.Chtimes(lp, mod, mod)
	c := memClient{fs}
	items, err := PlanSync(c, local, "/www", "down", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Action != "download" {
		t.Fatalf("plan: %+v", items)
	}
	if err := Run(t.Context(), c, items, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	names, _ := os.ReadDir(local)
	if len(names) != 1 || names[0].Name() != "logo.png" {
		t.Fatalf("local folder: %v", names)
	}
}

// Two remote names that would be one file on the Mac stop a download, and a
// download that cannot be put in place leaves no temporary copy.
func TestDownloadCollisionsAndLeftovers(t *testing.T) {
	dir := t.TempDir()
	fs := newMemFS()
	fs.put("/www/d/README.txt", "a")
	fs.put("/www/d/readme.txt", "b")
	fs.put("/www/x", "data")
	c := memClient{fs}
	if caseInsensitive(dir) {
		if err := DownloadInto(t.Context(), c, "/www/d", dir, Opts{}, nil); err == nil {
			t.Fatal("README.txt and readme.txt went into one file")
		}
	}
	os.Mkdir(filepath.Join(dir, "x"), 0o755)
	if err := DownloadInto(t.Context(), c, "/www/x", dir, Opts{}, nil); err == nil {
		t.Fatal("a file took the place of a folder")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), "ftport-part") {
			t.Fatalf("temporary copy left: %s", e.Name())
		}
	}
}

// noChmodClient is an SFTP server that lists permissions but refuses chmod.
type noChmodClient struct{ memClient }

func (c noChmodClient) Chmod(string, uint32) error { return errors.New("permission denied") }

// An overwrite on such a server writes the file in place instead of failing.
func TestStoreFileChmodRefused(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "old")
	c := noChmodClient{memClient{fs}}
	existing := Entry{Name: "a.php", Path: "/www/a.php", Size: 3, Mode: "-rw-r--r--"}
	if err := StoreFile(c, "/www/a.php", strings.NewReader("new"), true, &existing); err != nil {
		t.Fatal(err)
	}
	if fs.get("/www/a.php") != "new" {
		t.Fatalf("server has %q", fs.get("/www/a.php"))
	}
}

func TestLsModeRoundTrip(t *testing.T) {
	for _, m := range []os.FileMode{0o644, 0o755, 0o755 | os.ModeSetgid, 0o644 | os.ModeSetuid, 0o777 | os.ModeSticky} {
		want := uint32(m.Perm())
		if m&os.ModeSetuid != 0 {
			want |= 0o4000
		}
		if m&os.ModeSetgid != 0 {
			want |= 0o2000
		}
		if m&os.ModeSticky != 0 {
			want |= 0o1000
		}
		if got, ok := parseMode(lsMode(m)); !ok || got != want {
			t.Errorf("%v → %q → %o, want %o", m, lsMode(m), got, want)
		}
	}
}

// hiddenClient is an FTP server whose LIST leaves out dot files.
type hiddenClient struct{ memClient }

func (c hiddenClient) List(dir string) ([]Entry, error) {
	list, err := c.memClient.List(dir)
	return slices.DeleteFunc(list, func(e Entry) bool { return strings.HasPrefix(e.Name, ".") }), err
}

// A file the listing does not show is not "missing" when the server has it.
func TestLstatUnlistedFile(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/.env", "SECRET=1")
	c := hiddenClient{memClient{fs}}
	if e, err := Existing(c, "/www/.env"); err != nil || e == nil {
		t.Fatalf("Existing: %v %v", e, err)
	}
	if e, err := Existing(c, "/www/.nothing"); err != nil || e != nil {
		t.Fatalf("Existing of a missing file: %v %v", e, err)
	}
}

func TestLoadSettingsDefaults(t *testing.T) {
	t.Setenv("FTPORT_HOME", t.TempDir())
	before := slices.Clone(DefaultHistoryExcludes)
	if err := SaveSettings(Settings{Workers: 2, HistoryExclude: []string{"*.sql", "*.bak"}}); err != nil {
		t.Fatal(err)
	}
	s := LoadSettings()
	if !slices.Equal(DefaultHistoryExcludes, before) {
		t.Fatalf("defaults changed: %v", DefaultHistoryExcludes[:3])
	}
	if !filepath.IsAbs(s.DownloadDir) {
		t.Fatalf("an empty download folder must fall back to the default, got %q", s.DownloadDir)
	}
}

// A cancel that arrives as soon as the job is picked up is not lost.
func TestQueueCancelRightAway(t *testing.T) {
	q := &Queue{}
	q.jobs = []*Job{{ID: "j", Status: JobQueued}}
	j := q.next()
	q.Cancel("j")
	if j.ctx.Err() == nil {
		t.Fatal("the cancel was lost")
	}
}

// The same remote file cannot be open twice under two local copies, and an
// upload of a closed session neither lands after a newer save of the
// reopened file nor changes the new session.
func TestEditCloseAndReopen(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www"}
	ed := newTestEditor(t, fs, site)
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	site.LocalPath = t.TempDir()
	if _, err := ed.Open("x", "/www/a.php", EditAsk); err == nil {
		t.Fatal("the file was opened a second time with another local copy")
	}
	site.LocalPath = ""

	started, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	fs.storeHook = func(string) { first.Do(func() { close(started); <-release }) }
	os.WriteFile(s.Local, []byte("v1"), 0o600)
	go ed.upload(s.Local)
	<-started
	ed.Close(s.ID) // while v1 is uploading
	s2, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(s2.Local); string(b) != "v1" {
		t.Fatalf("reopening replaced the copy being uploaded: %q", b)
	}
	os.WriteFile(s2.Local, []byte("v2"), 0o600)
	go ed.upload(s2.Local)
	time.Sleep(100 * time.Millisecond)
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && fs.get("/www/a.php") != "v2" {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if got := fs.get("/www/a.php"); got != "v2" {
		t.Fatalf("server has %q, want v2", got)
	}
	if ss := ed.Sessions(); len(ss) != 1 || ss[0].Uploads != 1 || ss[0].State != "watching" {
		t.Fatalf("sessions: %+v", ss)
	}
}

// A key protected by a passphrase takes it from the site's saved password
// and, without one, asks for it (ErrNeedsSecret) instead of failing.
func TestSFTPKeyPassphrase(t *testing.T) {
	keyring.MockInit()
	t.Setenv("SSH_AUTH_SOCK", "")
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	blk, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("segreta"))
	if err != nil {
		t.Fatal(err)
	}
	kf := filepath.Join(t.TempDir(), "id_ed25519")
	os.WriteFile(kf, pem.EncodeToMemory(blk), 0o600)
	site := &Site{ID: "k1", Protocol: ProtoSFTP, Host: "127.0.0.1", Port: 1, User: "u", Auth: AuthKey, KeyFile: kf}
	if _, err := Connect(site, ""); !errors.Is(err, ErrNeedsSecret) {
		t.Fatalf("no passphrase: %v", err)
	}
	SetPassword(site.ID, "sbagliata")
	if _, err := Connect(site, ""); !errors.Is(err, ErrNeedsSecret) || !strings.Contains(err.Error(), "non valida") {
		t.Fatalf("wrong passphrase: %v", err)
	}
	SetPassword(site.ID, "segreta")
	// the key opens: the error is now the connection (nothing listens on port 1)
	if _, err := Connect(site, ""); err == nil || errors.Is(err, ErrNeedsSecret) || strings.Contains(err.Error(), "key file") {
		t.Fatalf("right passphrase: %v", err)
	}
}
