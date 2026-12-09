package core

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pkg/sftp"
	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/ssh"
)

// Regression tests for the destructive cases found in the code review.

func writeLocal(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A sync down from a remote folder that does not exist (a typo) used to plan
// the deletion of the whole local folder.
func TestSyncDownRefusesMissingRemote(t *testing.T) {
	local := t.TempDir()
	writeLocal(t, local, "index.php", "wp-content/themes/x/style.css")
	c := memClient{newMemFS()}
	for _, del := range []bool{true, false} {
		items, err := PlanSync(c, local, "/public_htm", "down", del, nil)
		if !errors.Is(err, ErrNotFound) || len(items) != 0 {
			t.Fatalf("delete=%v: items=%v err=%v, want ErrNotFound and no plan", del, items, err)
		}
	}
	// up to a folder that does not exist yet still creates it
	items, err := PlanSync(c, local, "/new/site", "up", true, nil)
	if err != nil || items[0].Action != "mkdir-remote" || Summarize(items).Transfers != 2 || Summarize(items).Deletes != 0 {
		t.Fatalf("up: %v %+v", err, items)
	}
}

// flakyStat fails Stat with an error that is not "not found".
type flakyStat struct{ memClient }

func (flakyStat) Stat(string) (Entry, error) { return Entry{}, errors.New("connection reset by peer") }

// Any other error reading the remote folder stops the plan instead of being
// taken for an empty folder.
func TestSyncStopsOnRemoteErrors(t *testing.T) {
	local := t.TempDir()
	writeLocal(t, local, "a.php")
	for _, dir := range []string{"up", "down"} {
		if items, err := PlanSync(flakyStat{memClient{newMemFS()}}, local, "/site", dir, true, nil); err == nil {
			t.Fatalf("%s: no error, plan %+v", dir, items)
		}
	}
}

// Local deletions of a sync go to the Trash, and only those planned.
func TestSyncDeletesLocalToTrash(t *testing.T) {
	var trashed []string
	old := trashLocal
	trashLocal = func(p string) error { trashed = append(trashed, p); return os.RemoveAll(p) }
	t.Cleanup(func() { trashLocal = old })

	local := t.TempDir()
	writeLocal(t, local, "keep.php", "gone.php", "old/x.css")
	fs := newMemFS()
	fs.put("/site/keep.php", "x")
	c := memClient{fs}
	items, err := PlanSync(c, local, "/site", "down", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), c, items, Opts{}, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(local, "gone.php"), filepath.Join(local, "old")}
	slices.Sort(trashed)
	if !slices.Equal(trashed, want) {
		t.Fatalf("trashed %v, want %v", trashed, want)
	}
	if _, err := os.Stat(filepath.Join(local, "keep.php")); err != nil {
		t.Fatal(err)
	}
}

func TestUnapprovedDeletes(t *testing.T) {
	items := []Item{
		{Action: "upload", Rel: "a"},
		{Action: "delete-remote", Rel: "b"},
		{Action: "delete-local", Rel: "c/"},
	}
	approved := DeleteKeys(items)
	if bad := UnapprovedDeletes(items, approved); len(bad) != 0 {
		t.Fatalf("approved plan refused: %v", bad)
	}
	items = append(items, Item{Action: "delete-remote", Rel: "wp-config.php"})
	if bad := UnapprovedDeletes(items, approved); !slices.Equal(bad, []string{"delete-remote wp-config.php"}) {
		t.Fatalf("got %v", bad)
	}
	if bad := UnapprovedDeletes(items, nil); len(bad) != 3 {
		t.Fatalf("nothing approved: got %v", bad)
	}
}

// evilList adds names a malicious server could send.
type evilList struct{ memClient }

func (c evilList) List(dir string) ([]Entry, error) {
	out, err := c.memClient.List(dir)
	for _, n := range []string{"../../escaped.txt", "a/../../b", "..", "."} {
		out = append(out, Entry{Name: n, Path: path.Join(dir, n), Size: 4})
	}
	return out, err
}

// Names with a slash, "." or ".." are dropped: they would make a download
// write outside the chosen folder.
func TestUnsafeNamesAreDropped(t *testing.T) {
	fs := newMemFS()
	fs.put("/dir/ok.txt", "fine")
	fs.put("/escaped.txt", "evil")
	fs.put("/b", "evil")
	c := newGuarded(evilList{memClient{fs}}, &Site{})
	dest := filepath.Join(t.TempDir(), "a", "b")
	os.MkdirAll(dest, 0o755)
	items, err := PlanDownload(c, "/dir", dest, Opts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Action == "download" && it.Local != filepath.Join(dest, "dir", "ok.txt") {
			t.Fatalf("unexpected download to %s", it.Local)
		}
	}
	if len(items) != 2 {
		t.Fatalf("plan: %+v", items)
	}
}

// ---------------------------------------------------------------- SFTP

// startSFTP serves the local filesystem over SFTP, accepting any password.
func startSFTP(t *testing.T) *Site {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					if nch.ChannelType() != "session" {
						nch.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, in, err := nch.Accept()
					if err != nil {
						continue
					}
					go func() {
						for req := range in {
							ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
							req.Reply(ok, nil)
							if ok {
								if srv, err := sftp.NewServer(ch); err == nil {
									srv.Serve()
								}
								ch.Close()
							}
						}
					}()
				}
			}()
		}
	}()
	t.Setenv("HOME", t.TempDir()) // no ~/.ssh/known_hosts
	t.Setenv("FTPORT_HOME", t.TempDir())
	hk := signer.PublicKey()
	return &Site{ID: "t", Protocol: ProtoSFTP, Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u",
		Auth: AuthPassword, TrustedHostKey: TrustedKey(hk.Type(), ssh.FingerprintSHA256(hk))}
}

// Deleting a folder that holds a symlink to another folder removes the link,
// never the files of the folder it points to.
func TestSFTPRemoveAllKeepsLinkTargets(t *testing.T) {
	site := startSFTP(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	shared := filepath.Join(root, "shared")
	writeLocal(t, shared, "important.txt")
	dir := filepath.Join(root, "site")
	writeLocal(t, dir, "old.html", "sub/a.css")
	os.Symlink(shared, filepath.Join(dir, "uploads"))
	os.Symlink(shared, filepath.Join(root, "www"))

	c, err := dialSFTP(site, "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if e, err := Lstat(c, filepath.Join(root, "www")); err != nil || !e.IsLink || !e.IsDir {
		t.Fatalf("Lstat of a link to a folder: %+v %v", e, err)
	}
	if err := RemoveAll(c, dir); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAll(c, filepath.Join(root, "www")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shared, "important.txt")); err != nil {
		t.Fatalf("the link target lost its files: %v", err)
	}
	for _, gone := range []string{dir, filepath.Join(root, "www")} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s still there: %v", gone, err)
		}
	}
}

// An upload of a file over SFTP replaces the target and keeps its mode.
func TestSFTPStoreFile(t *testing.T) {
	site := startSFTP(t)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	target := filepath.Join(dir, "a.php")
	os.WriteFile(target, []byte("old"), 0o640)
	c, err := dialSFTP(site, "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	data := strings.Repeat("0123456789", 100_000) // many packets: concurrent writes
	ex, _ := c.Stat(target)
	var n int64
	r := countingReader{strings.NewReader(data), counter{ctx: t.Context(), n: &n}, int64(len(data))}
	if err := StoreFile(c, target, r, true, &ex); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(target)
	st, _ := os.Stat(target)
	if string(got) != data || st.Mode().Perm() != 0o640 || n != int64(len(data)) {
		t.Fatalf("len %d, mode %o, counted %d", len(got), st.Mode().Perm(), n)
	}
}

// ---------------------------------------------------------------- replace

// renamer is a server that refuses to rename over an existing file.
type renamer struct {
	files   map[string]string
	failTmp bool // the rename of the temporary file fails
	failOld bool // putting the original back fails too
}

func (r *renamer) rename(a, b string) error {
	if _, ok := r.files[a]; !ok {
		return errors.New("550 not found")
	}
	if _, ok := r.files[b]; ok {
		return errors.New("553 exists")
	}
	if r.failTmp && strings.HasSuffix(a, ".part") || r.failOld && strings.Contains(a, ".ftport-old-") {
		return errors.New("451 local error")
	}
	r.files[b] = r.files[a]
	delete(r.files, a)
	return nil
}

func (r *renamer) remove(p string) error { delete(r.files, p); return nil }

func TestReplaceAsideNeverLosesTheFile(t *testing.T) {
	first := errors.New("553 exists")
	r := &renamer{files: map[string]string{"/w/a.php": "old", "/w/.a.part": "new"}}
	if err := replaceAside(r.rename, r.remove, func(string) bool { return false }, "/w/.a.part", "/w/a.php", first); err != nil || r.files["/w/a.php"] != "new" || len(r.files) != 1 {
		t.Fatalf("plain case: %v %v", err, r.files)
	}
	r = &renamer{files: map[string]string{"/w/a.php": "old", "/w/.a.part": "new"}, failTmp: true}
	if err := replaceAside(r.rename, r.remove, func(string) bool { return false }, "/w/.a.part", "/w/a.php", first); err == nil || r.files["/w/a.php"] != "old" {
		t.Fatalf("tmp rename fails: %v %v, want the original back", err, r.files)
	}
	r = &renamer{files: map[string]string{"/w/a.php": "old", "/w/.a.part": "new"}, failTmp: true, failOld: true}
	err := replaceAside(r.rename, r.remove, func(string) bool { return false }, "/w/.a.part", "/w/a.php", first)
	var kept string
	for p, v := range r.files {
		if v == "old" {
			kept = p
		}
	}
	if err == nil || kept == "" || !strings.Contains(err.Error(), kept) {
		t.Fatalf("restore fails: %v %v, want the original's path in the error", err, r.files)
	}
	r = &renamer{files: map[string]string{"/w/.a.part": "new"}}
	if err := replaceAside(r.rename, r.remove, func(string) bool { return false }, "/w/.a.part", "/w/missing/a.php", first); err != first {
		t.Fatalf("target cannot be moved aside: %v, want the first error", err)
	}
}

// chmodSpy is an FTP-like client that records SITE CHMOD.
type chmodSpy struct {
	memFTP
	calls *int
}

func (c chmodSpy) CanChmod(string, uint32) bool { *c.calls++; return true }
func (c chmodSpy) Chmod(p string, m uint32) error {
	*c.calls++
	return c.memFTP.Chmod(p, m)
}

// A read-only site gets no command that writes, not even a chmod to the same
// mode used to probe SITE CHMOD.
func TestStoreFileReadOnlyWritesNothing(t *testing.T) {
	fs := newMemFS()
	fs.put("/w/a.php", "old")
	calls := 0
	c := newGuarded(chmodSpy{memFTP{memClient{fs}, true}, &calls}, &Site{ReadOnly: true})
	ex, _ := c.Stat("/w/a.php")
	if err := StoreFile(c, "/w/a.php", strings.NewReader("new"), true, &ex); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("err = %v", err)
	}
	if calls != 0 || fs.get("/w/a.php") != "old" {
		t.Fatalf("chmod calls %d, content %q", calls, fs.get("/w/a.php"))
	}
}

// ---------------------------------------------------------------- editing

// Closing an edit whose last save did not reach the server keeps the local
// copy, the only one of that work.
func TestEditCloseKeepsUnsavedCopy(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www"} // no local folder: the copy is in the cache
	t.Setenv("HOME", t.TempDir())
	ed := newTestEditor(t, fs, site)
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(s.Local, []byte("v1"), 0o600)
	ed.upload(s.Local)
	if kept := ed.Close(s.ID); kept != "" {
		t.Fatalf("uploaded copy kept at %s", kept)
	}
	if _, err := os.Stat(s.Local); !os.IsNotExist(err) {
		t.Fatalf("cache copy not removed: %v", err)
	}

	s, err = ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	ed.DropConn("x") // the server is gone: the upload fails
	ed.Dial = func(*Site, string) (Client, error) { return nil, errors.New("connection refused") }
	os.WriteFile(s.Local, []byte("v2 unsaved"), 0o600)
	ed.upload(s.Local)
	if kept := ed.Close(s.ID); kept != s.Local {
		t.Fatalf("kept = %q, want %q", kept, s.Local)
	}
	if got, _ := os.ReadFile(s.Local); string(got) != "v2 unsaved" {
		t.Fatalf("local copy %q", got)
	}
}

// ---------------------------------------------------------------- FTP links

// listFTPServer serves LIST over PASV, CWD and DELE for a fixed tree.
func listFTPServer(t *testing.T, listing map[string]string, dirs map[string]bool) (int, func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var got []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				w := func(s string) { conn.Write([]byte(s + "\r\n")) }
				w("220 fake")
				var data net.Listener
				cwd := "/"
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					line := sc.Text()
					mu.Lock()
					got = append(got, line)
					mu.Unlock()
					cmd, arg, _ := strings.Cut(line, " ")
					switch strings.ToUpper(cmd) {
					case "USER":
						w("331 password")
					case "PASS":
						w("230 in")
					case "FEAT":
						w("211 End")
					case "TYPE":
						w("200 ok")
					case "PWD":
						w(fmt.Sprintf("257 %q is current", cwd))
					case "CWD":
						if dirs[arg] {
							cwd = arg
							w("250 ok")
						} else {
							w("550 not a directory")
						}
					case "DELE":
						w("250 deleted")
					case "PASV":
						data, _ = net.Listen("tcp", "127.0.0.1:0")
						p := data.Addr().(*net.TCPAddr).Port
						w(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", p/256, p%256))
					case "LIST":
						dc, err := data.Accept()
						data.Close()
						if err != nil {
							return
						}
						w("150 here")
						io.WriteString(dc, listing[arg])
						dc.Close()
						w("226 done")
					case "QUIT":
						w("221 bye")
						return
					default:
						w("502 not implemented")
					}
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(got) }
}

// A symlink to a folder listed by LIST opens as a folder, and deleting it
// deletes the link only.
func TestFTPLinkToFolder(t *testing.T) {
	listing := map[string]string{"/": strings.Join([]string{
		"drwxr-xr-x 2 u g 4096 Jan 01 00:00 public_html",
		"lrwxrwxrwx 1 u g 11 Jan 01 00:00 www -> public_html",
		"lrwxrwxrwx 1 u g 6 Jan 01 00:00 conf -> a.conf",
		"-rw-r--r-- 1 u g 3 Jan 01 00:00 a.conf",
	}, "\r\n") + "\r\n"}
	port, cmds := listFTPServer(t, listing, map[string]bool{"/": true, "/public_html": true, "/www": true})
	c, err := dialFTP(&Site{Protocol: ProtoFTP, Host: "127.0.0.1", Port: port, User: "u"}, "p")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	list, err := c.List("/")
	if err != nil {
		t.Fatal(err)
	}
	kind := map[string]string{}
	for _, e := range list {
		kind[e.Name] = fmt.Sprintf("dir=%v link=%v", e.IsDir, e.IsLink)
	}
	if kind["www"] != "dir=true link=true" || kind["conf"] != "dir=false link=true" || kind["public_html"] != "dir=true link=false" {
		t.Fatalf("entries: %v", kind)
	}
	if err := RemoveAll(c, "/www"); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(cmds(), "\n")
	if !strings.Contains(all, "DELE /www") || strings.Contains(all, "LIST /www") || strings.Contains(all, "RMD") {
		t.Fatalf("commands:\n%s", all)
	}
}

// ---------------------------------------------------------------- import

func TestFileZillaProtocols(t *testing.T) {
	for proto, want := range map[int]Protocol{0: ProtoFTPS, 1: ProtoSFTP, 3: ProtoFTPSImplicit, 4: ProtoFTPS, 6: ProtoFTP} {
		im, ok := fzToSite(fzServer{Host: "h", Protocol: proto, Logontype: 1}, "")
		if !ok || im.Site.Protocol != want {
			t.Errorf("FileZilla protocol %d → %q, want %q", proto, im.Site.Protocol, want)
		}
	}
}

// A re-import can be refused by check, and a site moved to another host
// loses the password of the old one.
func TestApplyImportGuards(t *testing.T) {
	keyring.MockInit()
	t.Setenv("FTPORT_HOME", t.TempDir())
	first := []Imported{
		{Site: Site{Name: "a", Host: "a.example", Protocol: ProtoFTPS, ImportedFrom: "filezilla:a"}, Password: "pa"},
		{Site: Site{Name: "b", Host: "b.example", Protocol: ProtoFTPS, ImportedFrom: "filezilla:b"}, Password: "pb"},
	}
	if _, err := ApplyImport("filezilla", first, nil, nil); err != nil {
		t.Fatal(err)
	}
	st, _ := LoadStore()
	a, _ := st.Find("a")
	b, _ := st.Find("b")

	moved := []Imported{
		{Site: Site{Name: "a", Host: "evil.example", Protocol: ProtoFTPS, ImportedFrom: "filezilla:a"}},
		{Site: Site{Name: "b", Host: "new.example", Protocol: ProtoFTPS, ImportedFrom: "filezilla:b"}},
	}
	refuseA := func(old, updated Site) error {
		if old.Name == "a" {
			return errors.New("refused")
		}
		return nil
	}
	res, err := ApplyImport("filezilla", moved, nil, refuseA)
	if err != nil || res.Updated != 1 || len(res.Skipped) != 1 {
		t.Fatalf("res %+v err %v", res, err)
	}
	st, _ = LoadStore()
	if s, _ := st.Find(a.ID); s.Host != "a.example" {
		t.Fatalf("refused site changed: %s", s.Host)
	}
	if pw, _ := GetPassword(a.ID); pw != "pa" {
		t.Fatal("refused site lost its password")
	}
	if s, _ := st.Find(b.ID); s.Host != "new.example" {
		t.Fatalf("site b not updated: %s", s.Host)
	}
	if HasPassword(b.ID) {
		t.Fatal("password of the old host kept for the new one")
	}
}
