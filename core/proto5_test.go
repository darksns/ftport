package core

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/ssh"
	"howett.net/plist"
)

// sshProbe records what a client tried to log in with.
type sshProbe struct {
	mu        sync.Mutex
	passwords []string
	keys      int
}

func (p *sshProbe) seen() ([]string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.passwords), p.keys
}

// timesCmd serves files from memory and refuses to set times while refuse
// is set, as some SFTP servers always do.
type timesCmd struct {
	sftp.FileCmder
	refuse *atomic.Bool
}

func (c timesCmd) Filecmd(r *sftp.Request) error {
	if r.Method == "Setstat" {
		if c.refuse.Load() {
			return sftp.ErrSSHFxPermissionDenied
		}
		return nil
	}
	return c.FileCmder.Filecmd(r)
}

// fakeSSH is an SSH server serving SFTP from memory. It records every login
// attempt and accepts only the password "pw-ok"; refuseTimes makes it refuse
// to set modification times.
func fakeSSH(t *testing.T, refuseTimes *atomic.Bool) (*Site, *sshProbe) {
	t.Helper()
	probe := &sshProbe{}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			probe.mu.Lock()
			probe.passwords = append(probe.passwords, string(pw))
			probe.mu.Unlock()
			if string(pw) == "pw-ok" {
				return nil, nil
			}
			return nil, errors.New("wrong password")
		},
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			probe.mu.Lock()
			probe.keys++
			probe.mu.Unlock()
			return nil, errors.New("key not authorized")
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	mem := sftp.InMemHandler()
	handlers := sftp.Handlers{FileGet: mem.FileGet, FilePut: mem.FilePut, FileCmd: timesCmd{mem.FileCmd, refuseTimes}, FileList: mem.FileList}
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
								sftp.NewRequestServer(ch, handlers).Serve()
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
	t.Setenv("SSH_AUTH_SOCK", "") // the user's agent stays out of it
	hk := signer.PublicKey()
	return &Site{ID: "s5", Protocol: ProtoSFTP, Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u",
		Auth: AuthPassword, TrustedHostKey: TrustedKey(hk.Type(), ssh.FingerprintSHA256(hk))}, probe
}

// encryptedKey writes a private key protected by passphrase.
func encryptedKey(t *testing.T, passphrase string) string {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	blk, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	kf := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(kf, pem.EncodeToMemory(blk), 0o600); err != nil {
		t.Fatal(err)
	}
	return kf
}

// A key file left in the settings counts only with key authentication: a
// site switched to password or agent logs in with its password, which is
// never taken for the key's passphrase. With key authentication the password
// is the passphrase and never reaches the server.
func TestSFTPKeyFileOnlyWithKeyAuth(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	site, probe := fakeSSH(t, new(atomic.Bool))
	kf := encryptedKey(t, "segreta")

	for _, auth := range []AuthType{AuthPassword, AuthAgent} {
		for _, file := range []string{kf, filepath.Join(t.TempDir(), "missing")} {
			s := *site
			s.Auth, s.KeyFile = auth, file
			c, err := dialSFTP(&s, "pw-ok")
			if err != nil {
				t.Fatalf("auth %s, key file %s left over: %v", auth, filepath.Base(file), err)
			}
			c.Close()
		}
	}
	if pws, keys := probe.seen(); keys != 0 || len(pws) != 4 || slices.ContainsFunc(pws, func(p string) bool { return p != "pw-ok" }) {
		t.Fatalf("attempts: passwords %q, keys %d", pws, keys)
	}

	s := *site
	s.Auth, s.KeyFile = AuthKey, kf
	_, err := dialSFTP(&s, "segreta")
	if err == nil || errors.Is(err, ErrNeedsSecret) || !strings.Contains(err.Error(), "rifiutato la chiave") {
		t.Fatalf("key refused by the server: %v", err)
	}
	if pws, keys := probe.seen(); keys == 0 || slices.Contains(pws, "segreta") {
		t.Fatalf("key login: passwords %q, keys %d", pws, keys)
	}
}

// Only "not found" in the Keychain means no saved password: when it cannot
// be read the CLI must still refuse to move the site to another host.
func TestHasPasswordFailsClosed(t *testing.T) {
	keyring.MockInitWithError(errors.New("keychain locked"))
	t.Cleanup(keyring.MockInit)
	if !HasPassword("hp1") {
		t.Fatal("an unreadable Keychain counted as no password")
	}
	keyring.MockInit()
	if HasPassword("hp1") {
		t.Fatal("no password saved, HasPassword is true")
	}
	SetPassword("hp1", "x")
	if !HasPassword("hp1") {
		t.Fatal("saved password not found")
	}
}

const fzSites = `<?xml version="1.0" encoding="UTF-8"?>
<FileZilla3>
  <Servers>
    <Folder expanded="1">Clienti
      <Server>
        <Host>a.example</Host><Port>21</Port><Protocol>4</Protocol><Logontype>1</Logontype>
        <User>ua</User><Pass encoding="base64">cGE=</Pass><Name>A</Name>
      </Server>
    </Folder>
    <Server>
      <Host>b.example</Host><Port>21</Port><Protocol>4</Protocol><Logontype>1</Logontype>
      <User>ub</User><Name>B</Name>
    </Server>
  </Servers>
</FileZilla3>
`

// FileZilla sites are recognised by their place in FileZilla, whatever
// folder the import puts them in (the app uses "FileZilla", the CLI none or
// --folder), and sites saved with the old key, which included that folder,
// are updated and get the new one instead of being imported twice.
func TestFileZillaReimportKey(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	file := filepath.Join(t.TempDir(), "sitemanager.xml")
	os.WriteFile(file, []byte(fzSites), 0o600)
	parse := func(prefix string) []Imported {
		t.Helper()
		items, skipped, err := ParseFileZilla(file, prefix)
		if err != nil || len(items) != 2 || len(skipped) != 0 {
			t.Fatalf("parse %q: %d items, skipped %v, %v", prefix, len(items), skipped, err)
		}
		return items
	}
	sites := func() []Site {
		t.Helper()
		st, err := LoadStore()
		if err != nil {
			t.Fatal(err)
		}
		return st.Sites
	}

	t.Run("prefix", func(t *testing.T) {
		app, cli := parse("FileZilla"), parse("")
		for i := range app {
			if app[i].Site.ImportedFrom != cli[i].Site.ImportedFrom {
				t.Fatalf("keys differ with the prefix: %q / %q", app[i].Site.ImportedFrom, cli[i].Site.ImportedFrom)
			}
		}
		if app[0].Site.ImportedFrom != "filezilla:Clienti/A" || app[0].Site.Folder != "FileZilla/Clienti" || cli[0].Site.Folder != "Clienti" {
			t.Fatalf("site A: %+v / %+v", app[0].Site, cli[0].Site)
		}
	})

	t.Run("app then CLI", func(t *testing.T) {
		t.Setenv("FTPORT_HOME", t.TempDir())
		if res, err := ApplyImport("filezilla", parse("FileZilla"), nil, nil); err != nil || res.Added != 2 {
			t.Fatalf("first import: %+v %v", res, err)
		}
		Update(func(st *Store) error {
			a, _ := st.Find("FileZilla/Clienti/A")
			a.ReadOnly = true
			return nil
		})
		var checked []string
		check := func(old, updated Site) error {
			checked = append(checked, old.Name)
			if old.ReadOnly && !updated.ReadOnly {
				return errors.New("readOnly lost")
			}
			return nil
		}
		res, err := ApplyImport("filezilla", parse(""), nil, check)
		if err != nil || res.Added != 0 || res.Updated != 2 || len(res.Skipped) != 0 {
			t.Fatalf("CLI re-import: %+v %v", res, err)
		}
		if len(sites()) != 2 || !slices.Contains(checked, "A") {
			t.Fatalf("sites %+v, checked %v", sites(), checked)
		}
	})

	t.Run("old keys", func(t *testing.T) {
		t.Setenv("FTPORT_HOME", t.TempDir())
		// as earlier versions saved them: the app's prefix and a CLI --folder
		Update(func(st *Store) error {
			st.Upsert(Site{ID: "oa", Name: "A", Folder: "FileZilla/Clienti", Host: "a.example", Protocol: ProtoFTPS,
				ReadOnly: true, ImportedFrom: "filezilla:FileZilla/Clienti/A"})
			st.Upsert(Site{ID: "ob", Name: "B", Folder: "Lavoro", Host: "b.example", Protocol: ProtoFTPS,
				NoDelete: true, ImportedFrom: "filezilla:Lavoro/B"})
			return nil
		})
		res, err := ApplyImport("filezilla", parse("Lavoro"), nil, nil)
		if err != nil || res.Added != 0 || res.Updated != 2 {
			t.Fatalf("re-import over old keys: %+v %v", res, err)
		}
		got := map[string]Site{}
		for _, s := range sites() {
			got[s.ID] = s
		}
		if len(got) != 2 || got["oa"].ImportedFrom != "filezilla:Clienti/A" || got["ob"].ImportedFrom != "filezilla:B" ||
			!got["oa"].ReadOnly || !got["ob"].NoDelete || got["oa"].Folder != "FileZilla/Clienti" || got["ob"].Folder != "Lavoro" {
			t.Fatalf("sites after re-import: %+v", got)
		}
		// and from now on any prefix finds them
		if res, err := ApplyImport("filezilla", parse(""), nil, nil); err != nil || res.Added != 0 || res.Updated != 2 {
			t.Fatalf("second re-import: %+v %v", res, err)
		}
		if len(sites()) != 2 {
			t.Fatalf("duplicated: %+v", sites())
		}
	})
}

// Transmit sites are keyed on Transmit's own id, whatever folder the import
// uses; sites without an id are not keyed at all, so two of them are never
// merged into one.
func TestTransmitKeys(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	t.Setenv("FTPORT_HOME", t.TempDir())
	sftpCC := uint64('S')<<24 | uint64('F')<<16 | uint64('T')<<8 | uint64('P')
	item := func(name, host, id plist.UID) map[string]any {
		m := map[string]any{"$class": plist.UID(1), "name": name, "address": host, "protocol": sftpCC}
		if id != 0 {
			m["identifier"] = id
		}
		return m
	}
	objs := []any{"$null", map[string]any{"$classname": "TRConnectionItem"},
		"a", "a.example", "ID-A", "b", "b.example", "c", "c.example"}
	objs = append(objs, item(2, 3, 4), item(5, 6, 0), item(7, 8, 0))
	data, err := plist.Marshal(map[string]any{"$objects": objs}, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "Connections.transmitstore")
	os.WriteFile(file, data, 0o600)
	for _, prefix := range []string{"Transmit", ""} {
		items, skipped, err := ParseTransmit(file, prefix)
		if err != nil || len(items) != 3 || len(skipped) != 0 {
			t.Fatalf("parse %q: %+v %v %v", prefix, items, skipped, err)
		}
		keys := map[string]string{}
		for _, it := range items {
			keys[it.Site.Name] = it.Site.ImportedFrom
		}
		if keys["a"] != "transmit:ID-A" || keys["b"] != "" || keys["c"] != "" {
			t.Fatalf("keys with prefix %q: %v", prefix, keys)
		}
		if _, err := ApplyImport("transmit", items, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := LoadStore()
	names := map[string]int{}
	for _, s := range st.Sites {
		names[s.Name]++
	}
	// a is updated by the second import; b and c, without an id, are added
	// again rather than merged
	if names["a"] != 1 || names["b"] != 2 || names["c"] != 2 {
		t.Fatalf("sites: %v", names)
	}
}

// A re-import does not write the other client's login password over the
// passphrase of a site that uses a key file in FTPort.
func TestReimportKeepsKeyPassphrase(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	t.Setenv("FTPORT_HOME", t.TempDir())
	first := []Imported{
		{Site: Site{Name: "k", Host: "k.example", Protocol: ProtoSFTP, ImportedFrom: "transmit:k"}, Password: "login1"},
		{Site: Site{Name: "n", Host: "n.example", Protocol: ProtoSFTP, ImportedFrom: "transmit:n"}, Password: "login1"},
	}
	if _, err := ApplyImport("transmit", first, nil, nil); err != nil {
		t.Fatal(err)
	}
	st, _ := LoadStore()
	k, _ := st.Find("k")
	n, _ := st.Find("n")
	Update(func(st *Store) error {
		s, _ := st.Find(k.ID)
		s.Auth, s.KeyFile = AuthKey, "~/.ssh/id_ed25519"
		s, _ = st.Find(n.ID)
		s.Auth = AuthKey // no key file: the saved secret is a login password
		return nil
	})
	SetPassword(k.ID, "passphrase")
	again := []Imported{
		{Site: Site{Name: "k", Host: "k.example", Protocol: ProtoSFTP, ImportedFrom: "transmit:k"}, Password: "login2"},
		{Site: Site{Name: "n", Host: "n.example", Protocol: ProtoSFTP, ImportedFrom: "transmit:n"}, Password: "login2"},
	}
	if _, err := ApplyImport("transmit", again, nil, nil); err != nil {
		t.Fatal(err)
	}
	if pw, _ := GetPassword(k.ID); pw != "passphrase" {
		t.Fatalf("passphrase replaced by %q", pw)
	}
	if pw, _ := GetPassword(n.ID); pw != "login2" {
		t.Fatalf("login password of a key site without file: %q", pw)
	}
	st, _ = LoadStore()
	if s, _ := st.Find(k.ID); s.Auth != AuthKey || s.KeyFile == "" {
		t.Fatalf("key site changed: %+v", s)
	}
}

// SSH key and agent authentication apply to SFTP only: on FTP and FTPS the
// saved secret would be sent as the login password, so the connection is
// refused before anything is sent.
func TestFTPRefusesKeyAuth(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	port, cmds := fakeFTPServer(t, false)
	for _, proto := range []Protocol{ProtoFTP, ProtoFTPS} {
		for _, auth := range []AuthType{AuthKey, AuthAgent} {
			site := &Site{ID: "fk-" + string(auth), Protocol: proto, Host: "127.0.0.1", Port: port, User: "u", Auth: auth, KeyFile: "~/.ssh/id"}
			SetPassword(site.ID, "segreto")
			if _, err := Connect(site, ""); !errors.Is(err, ErrKeyAuthFTP) {
				t.Fatalf("%s with %s: %v", proto, auth, err)
			}
			if _, err := dialFTP(site, "segreto"); !errors.Is(err, ErrKeyAuthFTP) {
				t.Fatalf("dial %s with %s: %v", proto, auth, err)
			}
		}
	}
	if got := cmds(); len(got) != 0 {
		t.Fatalf("commands sent: %q", got)
	}
	c, err := dialFTP(&Site{Protocol: ProtoFTP, Host: "127.0.0.1", Port: port, User: "u", Auth: AuthPassword}, "p")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if !slices.Contains(cmds(), "PASS p") {
		t.Fatalf("password login: %q", cmds())
	}
}

// A key revoked in a known_hosts file is refused even if the site accepted
// it or another known_hosts file lists it as the host's key.
func TestRevokedHostKey(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("FTPORT_HOME", data)
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	const host = "example.com:22"
	addr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 22}
	k1, k2 := newHostKey(t, "ed25519"), newHostKey(t, "ed25519")
	userKnown, ourKnown := filepath.Join(home, ".ssh", "known_hosts"), knownHostsFile()
	good := "example.com " + string(ssh.MarshalAuthorizedKey(k1))
	revoked := "@revoked * " + string(ssh.MarshalAuthorizedKey(k1))
	trusted := &Site{TrustedHostKey: TrustedKey(k1.Type(), ssh.FingerprintSHA256(k1))}
	refused := func(s *Site, k ssh.PublicKey) bool {
		t.Helper()
		err := hostKeyCallback(s)(host, addr, k)
		var he *HostKeyError
		if err != nil && errors.As(err, &he) {
			t.Fatalf("revoked key offered for acceptance: %v", err)
		}
		return err != nil && strings.Contains(err.Error(), "revocata")
	}

	os.WriteFile(ourKnown, []byte(good), 0o600)
	if refused(&Site{}, k1) || refused(trusted, k1) {
		t.Fatal("good key refused")
	}
	// FTPort's file is read first and accepts it; ~/.ssh/known_hosts revokes it
	os.WriteFile(userKnown, []byte(revoked), 0o600)
	if !refused(&Site{}, k1) {
		t.Fatal("revoked key accepted through FTPort's known_hosts")
	}
	if !refused(trusted, k1) {
		t.Fatal("revoked key accepted because the site trusted it")
	}
	os.Remove(ourKnown)
	if !refused(trusted, k1) {
		t.Fatal("revoked key accepted because the site trusted it (one file)")
	}
	// revoked in FTPort's own file
	os.Remove(userKnown)
	os.WriteFile(ourKnown, []byte(revoked), 0o600)
	if !refused(trusted, k1) {
		t.Fatal("key revoked in FTPort's known_hosts accepted")
	}
	// another key of the host is not revoked by it
	if err := hostKeyCallback(&Site{TrustedHostKey: TrustedKey(k2.Type(), ssh.FingerprintSHA256(k2))})(host, addr, k2); err != nil {
		t.Fatalf("other key refused: %v", err)
	}
}

// Settings are replaced in one step: a reader never sees a half written
// file (it would take it for no settings) and no temporary file is left.
func TestSaveSettingsAtomic(t *testing.T) {
	t.Setenv("FTPORT_HOME", t.TempDir())
	if err := SaveSettings(LoadSettings()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var bad atomic.Int32
	stop := make(chan struct{})
	for w := 1; w <= 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				s := LoadSettings()
				s.Workers = w*100 + i
				if err := SaveSettings(s); err != nil {
					bad.Add(1)
				}
			}
		}()
	}
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, err := os.ReadFile(settingsFile())
				if err != nil || !json.Valid(data) {
					bad.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	if n := bad.Load(); n != 0 {
		t.Fatalf("%d torn reads or failed writes", n)
	}
	entries, _ := os.ReadDir(DataDir())
	if len(entries) != 1 || entries[0].Name() != "settings.json" {
		t.Fatalf("files left: %v", entries)
	}
	if fi, _ := os.Stat(settingsFile()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if w := LoadSettings().Workers; w < 100 {
		t.Fatalf("workers %d", w)
	}
}

// A server that refused to set a modification time is remembered for its
// account: new connections, also in a new process (a CLI run), plan with
// inexact times; once it sets one again it is forgotten.
func TestSFTPRefusedTimesRemembered(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	refuse := new(atomic.Bool)
	site, _ := fakeSSH(t, refuse)
	dial := func() Client {
		t.Helper()
		c, err := dialSFTP(site, "pw-ok")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	when := time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC)
	c1 := dial()
	if !ExactTimes(c1) {
		t.Fatal("new server not exact")
	}
	refuse.Store(true)
	if err := c1.SetModTime("/a.txt", when); err == nil {
		t.Fatal("refused Setstat succeeded")
	}
	if ExactTimes(c1) {
		t.Fatal("connection still exact after a refusal")
	}
	c2 := dial()
	if ExactTimes(c2) {
		t.Fatal("new connection to the same server plans with exact times")
	}
	// another account on the same server is not concerned
	other := *site
	other.User = "v"
	if timesRefused(ServerOf(&other)) {
		t.Fatal("another account marked")
	}
	// a new process reads it from DataDir
	refusedTimes.Lock()
	refusedTimes.m = nil
	refusedTimes.Unlock()
	c3 := dial()
	if ExactTimes(c3) {
		t.Fatal("not remembered across processes")
	}
	refuse.Store(false)
	if err := c3.SetModTime("/a.txt", when); err != nil {
		t.Fatal(err)
	}
	refusedTimes.Lock()
	refusedTimes.m = nil
	refusedTimes.Unlock()
	if c4 := dial(); !ExactTimes(c4) {
		t.Fatal("server that sets times again still inexact")
	}
	if ExactTimes(c1) {
		t.Fatal("the connection that saw a refusal became exact") // its uploads carry the upload time
	}
}

// Without MLSD the listing has no exact times: MFMT is not sent, so an
// uploaded file keeps the upload time instead of a time the listing would
// show up to a minute earlier (and sync would upload it again every time).
func TestFTPNoMFMTWithoutMLSD(t *testing.T) {
	for _, mlst := range []bool{false, true} {
		port, cmds := fakeFTPServer(t, mlst)
		c, err := dialFTP(&Site{Protocol: ProtoFTP, Host: "127.0.0.1", Port: port, User: "u"}, "p")
		if err != nil {
			t.Fatal(err)
		}
		c.SetModTime("/www/a.php", time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC))
		c.Close()
		sent := slices.ContainsFunc(cmds(), func(s string) bool { return strings.HasPrefix(s, "MFMT ") })
		if sent != mlst {
			t.Fatalf("mlst=%v: MFMT sent %v (%q)", mlst, sent, cmds())
		}
	}
}
