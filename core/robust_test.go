package core

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestParseMode(t *testing.T) {
	cases := map[string]int64{
		"-rw-r--r--": 0o644, "-rwx------": 0o700, "drwxrwxrwt": 0o1777,
		"-rwxr-sr-x": 0o2755, "-rwSr--r--": 0o4644, "lrwxrwxrwx": 0o777,
		"213-Status": -1, "-rwxrwxrwz": -1, "rw-r--r--": -1, "": -1,
	}
	for in, want := range cases {
		m, ok := parseMode(in)
		if want < 0 && ok || want >= 0 && (!ok || int64(m) != want) {
			t.Errorf("parseMode(%q) = %o, %v; want %o", in, m, ok, want)
		}
	}
}

func TestMlstMode(t *testing.T) {
	if m, ok := mlstMode("Listing /a\n modify=20150813175250;perm=adfr;size=951;type=file;UNIX.mode=0640;UNIX.owner=0; /a\nEnd"); !ok || m != 0o640 {
		t.Errorf("got %o %v", m, ok)
	}
	if _, ok := mlstMode("Listing\n type=file;size=3; /a=b.php\nEnd"); ok {
		t.Error("no UNIX.mode fact: want false")
	}
}

// memFTP is a memClient that, like FTP, does not list permissions but can
// read them and maybe set them.
type memFTP struct {
	memClient
	canChmod bool
}

func (c memFTP) ModeOf(p string) (uint32, bool) {
	e, err := c.Stat(p)
	if err != nil {
		return 0, false
	}
	c.fs.mu.Lock()
	defer c.fs.mu.Unlock()
	return c.fs.files[e.Path].mode, true
}
func (c memFTP) CanChmod(string, uint32) bool { return c.canChmod }
func (c memFTP) Chmod(p string, m uint32) error {
	if !c.canChmod {
		return errors.New("502 SITE CHMOD not implemented")
	}
	return c.memClient.Chmod(p, m)
}

func TestStoreFileKeepsPermissions(t *testing.T) {
	cases := []struct {
		name     string
		client   func(*memFS) Client
		existing func(*memFS) *Entry
		atomic   bool // expect a temporary file + rename
	}{
		{"FTP with SITE CHMOD", func(fs *memFS) Client { return memFTP{memClient{fs}, true} }, nil, true},
		{"FTP without SITE CHMOD", func(fs *memFS) Client { return memFTP{memClient{fs}, false} }, nil, false},
		{"FTP, permissions unknown", func(fs *memFS) Client { return memClient{fs} }, nil, false},
		{"SFTP (mode listed)", func(fs *memFS) Client { return memClient{fs} },
			func(fs *memFS) *Entry { e, _ := memClient{fs}.Stat("/w/a.php"); e.Mode = "-rw-------"; return &e }, true},
		{"link", func(fs *memFS) Client { return memFTP{memClient{fs}, true} },
			func(fs *memFS) *Entry { e, _ := memClient{fs}.Stat("/w/a.php"); e.IsLink = true; return &e }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newMemFS()
			fs.put("/w/a.php", "old")
			fs.files["/w/a.php"].mode = 0o600
			var stored []string
			fs.storeHook = func(p string) { stored = append(stored, p) }
			c := tc.client(fs)
			ex, _ := c.Stat("/w/a.php")
			existing := &ex
			if tc.existing != nil {
				existing = tc.existing(fs)
			}
			if err := StoreFile(c, "/w/a.php", strings.NewReader("new"), true, existing); err != nil {
				t.Fatal(err)
			}
			if got := fs.get("/w/a.php"); got != "new" {
				t.Fatalf("content %q", got)
			}
			if m := fs.files["/w/a.php"].mode; m != 0o600 {
				t.Fatalf("mode %o, want 600", m)
			}
			if viaTmp := stored[0] != "/w/a.php"; viaTmp != tc.atomic {
				t.Fatalf("stored to %v, want atomic=%v", stored, tc.atomic)
			}
			if len(fs.files) != 3 { // "/", "/w", "/w/a.php": no temporary file left
				t.Fatalf("leftover files: %v", fs.files)
			}
		})
	}
	// a new file always goes through a temporary name
	fs := newMemFS()
	fs.put("/w/x", "")
	var stored []string
	fs.storeHook = func(p string) { stored = append(stored, p) }
	if err := StoreFile(memFTP{memClient{fs}, false}, "/w/b.php", strings.NewReader("b"), true, nil); err != nil || fs.get("/w/b.php") != "b" || stored[0] == "/w/b.php" {
		t.Fatalf("new file: %v %v", err, stored)
	}
}

// fakeFTPServer answers the few commands the FTP client sends, records the
// rest, and serves MLST / STAT / SITE CHMOD for one file mode.
func fakeFTPServer(t *testing.T, mlst bool) (port int, cmds func() []string) {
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
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					line := sc.Text()
					mu.Lock()
					got = append(got, line)
					mu.Unlock()
					cmd, arg, _ := strings.Cut(line, " ")
					switch strings.ToUpper(cmd) {
					case "FEAT":
						feats := "211-Features:\r\n MFMT\r\n"
						if mlst {
							feats += " MLST type*;size*;modify*;UNIX.mode*;\r\n"
						}
						w(feats + "211 End")
					case "USER":
						w("331 password")
					case "PASS":
						w("230 in")
					case "TYPE", "OPTS":
						w("200 ok")
					case "PWD":
						w(`257 "/" is current`)
					case "MLST":
						w("250-Listing " + arg + "\r\n type=file;size=3;UNIX.mode=0640; " + arg + "\r\n250 End")
					case "STAT":
						w("213-Status of " + arg + ":\r\n-rw-r----- 1 u g 3 Jan 01 00:00 " + arg + "\r\n213 End")
					case "SITE":
						w("200 SITE CHMOD ok")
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

// The FTP library has no public way to send raw commands: we reach for its
// control connection. This fails if a library update moves it.
func TestFTPControlConn(t *testing.T) {
	for _, mlst := range []bool{true, false} {
		t.Run("mlst="+strconv.FormatBool(mlst), func(t *testing.T) {
			port, cmds := fakeFTPServer(t, mlst)
			c, err := dialFTP(&Site{Protocol: ProtoFTP, Host: "127.0.0.1", Port: port, User: "u"}, "p")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			fc := c.(*ftpClient)
			if control(fc.conn) == nil {
				t.Fatal("control connection not found in jlaffaye/ftp.ServerConn")
			}
			if m, ok := fc.ModeOf("/www/a b.php"); !ok || m != 0o640 {
				t.Fatalf("ModeOf = %o, %v", m, ok)
			}
			if !fc.CanChmod("/www/a b.php", 0o640) {
				t.Fatal("CanChmod = false")
			}
			if err := fc.Chmod("/www/a b.php", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := fc.Chmod("/www/x\r\nDELE /y", 0o755); err == nil {
				t.Fatal("command injection accepted")
			}
			if fc.ExactTimes() != mlst {
				t.Fatalf("ExactTimes = %v", fc.ExactTimes())
			}
			all := strings.Join(cmds(), "\n")
			want := "SITE CHMOD 640 /www/a b.php\nSITE CHMOD 755 /www/a b.php"
			if !strings.Contains(all, want) || strings.Contains(all, "DELE") {
				t.Fatalf("commands sent:\n%s", all)
			}
			if mlst != strings.Contains(all, "MLST /www/a b.php") {
				t.Fatalf("MLST use wrong (mlst=%v):\n%s", mlst, all)
			}
		})
	}
}

func newHostKey(t *testing.T, typ string) ssh.PublicKey {
	t.Helper()
	var pub any
	switch typ {
	case "ed25519":
		pub, _, _ = ed25519.GenerateKey(rand.Reader)
	case "ecdsa":
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		pub = &k.PublicKey
	case "rsa":
		k, _ := rsa.GenerateKey(rand.Reader, 2048)
		pub = &k.PublicKey
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestHostKeys(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("FTPORT_HOME", data)
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	const host = "example.com:22"
	addr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 22}
	k1, k2 := newHostKey(t, "ed25519"), newHostKey(t, "ed25519")
	ec, rk := newHostKey(t, "ecdsa"), newHostKey(t, "rsa")
	writeKnown := func(file string, lines ...string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	line := func(k ssh.PublicKey) string { return knownhosts.Line([]string{knownhosts.Normalize(host)}, k) }
	userKnown, ourKnown := filepath.Join(home, ".ssh", "known_hosts"), knownHostsFile()
	check := func(s *Site, k ssh.PublicKey) *HostKeyError {
		t.Helper()
		err := hostKeyCallback(s)(host, addr, k)
		if err == nil {
			return nil
		}
		var he *HostKeyError
		if !errors.As(err, &he) {
			t.Fatalf("unexpected error %v", err)
		}
		return he
	}

	// unknown host: ask, never accept silently
	if he := check(&Site{}, k1); he == nil || he.Info.Changed || he.Info.Fingerprint != ssh.FingerprintSHA256(k1) {
		t.Fatalf("unknown host: %+v", he)
	}
	if _, err := os.Stat(ourKnown); err == nil {
		t.Fatal("a key was written to known_hosts without asking")
	}
	// accepted for the site
	trusted := &Site{TrustedHostKey: TrustedKey(k1.Type(), ssh.FingerprintSHA256(k1))}
	if he := check(trusted, k1); he != nil {
		t.Fatalf("trusted key refused: %+v", he)
	}
	if he := check(trusted, k2); he == nil || !he.Info.Changed {
		t.Fatalf("changed trusted key: %+v", he)
	}
	// listed in ~/.ssh/known_hosts
	writeKnown(userKnown, line(k1))
	if he := check(&Site{}, k1); he != nil {
		t.Fatalf("known key refused: %+v", he)
	}
	if he := check(&Site{}, k2); he == nil || !he.Info.Changed {
		t.Fatalf("changed known key: %+v", he)
	}
	// a broken known_hosts file is skipped, never a reason to accept
	writeKnown(ourKnown, "@bogus-marker garbage")
	if _, err := knownhosts.New(ourKnown); err == nil {
		t.Fatal("test file should not parse")
	}
	if he := check(&Site{}, k1); he != nil {
		t.Fatalf("key in the good file refused: %+v", he)
	}
	os.Remove(userKnown)
	if he := check(&Site{}, k1); he == nil {
		t.Fatal("broken known_hosts accepted an unknown key")
	}
	os.Remove(ourKnown)

	// only the algorithms of known keys are offered
	if a := hostKeyAlgorithms(&Site{}, host, 22); a != nil {
		t.Fatalf("unknown host: %v", a)
	}
	writeKnown(userKnown, line(ec))
	if a := hostKeyAlgorithms(&Site{}, host, 22); !slices.Equal(a, []string{ssh.KeyAlgoECDSA256}) {
		t.Fatalf("ecdsa: %v", a)
	}
	writeKnown(userKnown, line(rk))
	a := hostKeyAlgorithms(&Site{TrustedHostKey: TrustedKey(k1.Type(), "SHA256:x")}, host, 22)
	if !slices.Contains(a, ssh.KeyAlgoRSASHA512) || !slices.Contains(a, ssh.KeyAlgoRSASHA256) || !slices.Contains(a, ssh.KeyAlgoED25519) {
		t.Fatalf("rsa + trusted ed25519: %v", a)
	}
}

func TestPasswordAnswers(t *testing.T) {
	var other bool
	ch := passwordAnswers("pw", &other)
	if a, err := ch("u", "", []string{"Password: "}, []bool{false}); err != nil || len(a) != 1 || a[0] != "pw" || other {
		t.Fatalf("password prompt: %v %v", a, err)
	}
	for _, q := range []string{"Verification code: ", "Codice OTP: ", "Token:"} {
		other = false
		if _, err := ch("u", "", []string{q}, []bool{false}); err == nil || !other {
			t.Errorf("%q answered with the password", q)
		}
	}
	other = false
	if _, err := ch("u", "", []string{"Username: "}, []bool{true}); err == nil || !other {
		t.Error("visible prompt answered with the password")
	}
}

func TestQueueSetWorkers(t *testing.T) {
	q := NewQueue(1)
	count := func() int { q.mu.Lock(); defer q.mu.Unlock(); return q.running }
	waitFor := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if count() == n {
				return
			}
		}
		t.Fatalf("running = %d, want %d", count(), n)
	}
	q.SetWorkers(4)
	waitFor(4)
	q.SetWorkers(2)
	waitFor(2)
	q.SetWorkers(0)
	waitFor(1)
}

// Saves reuse the editor's connection instead of logging in every time.
func TestEditReusesConnection(t *testing.T) {
	fs := newMemFS()
	fs.put("/www/a.php", "v0")
	site := &Site{ID: "x", RemotePath: "/www", LocalPath: t.TempDir()}
	ed := newTestEditor(t, fs, site)
	s, err := ed.Open("x", "/www/a.php", EditAsk)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range []string{"v1", "v2"} {
		os.WriteFile(s.Local, []byte(v), 0o644)
		ed.upload(s.Local)
		if got := fs.get("/www/a.php"); got != v {
			t.Fatalf("save %d: server has %q", i, got)
		}
	}
	if n := atomic.LoadInt32(&fs.dials); n != 1 {
		t.Fatalf("%d connections opened, want 1", n)
	}
	ed.DropConn("x")
	os.WriteFile(s.Local, []byte("v3"), 0o644)
	ed.upload(s.Local)
	if n := atomic.LoadInt32(&fs.dials); n != 2 || fs.get("/www/a.php") != "v3" {
		t.Fatalf("after DropConn: dials=%d server=%q", n, fs.get("/www/a.php"))
	}
	ed.Close(s.ID)
}

func TestUpsertForgetsTrustWhenMoved(t *testing.T) {
	st := &Store{}
	s := st.Upsert(Site{Name: "a", Host: "one.example", TrustedCert: "c", TrustedHostKey: "k"})
	same := *s
	same.Name = "renamed"
	if s = st.Upsert(same); s.TrustedCert != "c" || s.TrustedHostKey != "k" {
		t.Fatal("trust lost on a rename")
	}
	moved := *s
	moved.Host = "two.example"
	if s = st.Upsert(moved); s.TrustedCert != "" || s.TrustedHostKey != "" {
		t.Fatal("trust kept for another host")
	}
}
