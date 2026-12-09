package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

type sftpClient struct {
	ssh  *ssh.Client
	c    *sftp.Client
	home string
	// server is ServerOf the site: what the server's answer about setting
	// times is remembered under (refusedTimes)
	server string
	// inexact is set when the server refused to set a modification time:
	// uploaded files then carry the upload time, and comparing times for
	// equality would upload them again at every sync
	inexact atomic.Bool
}

func (c *sftpClient) ExactTimes() bool { return !c.inexact.Load() && !timesRefused(c.server) }

// refusedTimes remembers the SFTP servers (ServerOf) that refused to set a
// modification time. The flag on one connection is not enough: a sync
// planned on a new one (a queue worker, a preview, the next CLI run) would
// compare times for equality and upload every file again. It is kept for
// the process and in DataDir, so CLI runs share it; a server that later sets
// a time is taken off. The file is a hint: losing an update to another
// process only means learning it again at the next upload.
var refusedTimes struct {
	sync.Mutex
	file string          // the file m was read from (DataDir can change in tests)
	m    map[string]bool // server → refused
}

func refusedTimesFile() string { return filepath.Join(DataDir(), "settime-refused.json") }

// readRefusedTimes reads the saved list; a missing or unreadable file is
// an empty one. Callers hold refusedTimes.
func readRefusedTimes(file string) map[string]bool {
	m := map[string]bool{}
	var list []string
	if data, err := os.ReadFile(file); err == nil && json.Unmarshal(data, &list) == nil {
		for _, s := range list {
			m[s] = true
		}
	}
	return m
}

func timesRefused(server string) bool {
	refusedTimes.Lock()
	defer refusedTimes.Unlock()
	if f := refusedTimesFile(); refusedTimes.m == nil || refusedTimes.file != f {
		refusedTimes.file, refusedTimes.m = f, readRefusedTimes(f)
	}
	return refusedTimes.m[server]
}

// rememberTimes records whether server set a modification time. The file is
// written only when the answer changes.
func rememberTimes(server string, refused bool) {
	if server == "" || timesRefused(server) == refused {
		return
	}
	refusedTimes.Lock()
	defer refusedTimes.Unlock()
	f := refusedTimesFile()
	m := readRefusedTimes(f) // what other processes saved meanwhile
	if refused {
		m[server] = true
	} else {
		delete(m, server)
	}
	refusedTimes.file, refusedTimes.m = f, m
	list := make([]string, 0, len(m))
	for s := range m {
		list = append(list, s)
	}
	slices.Sort(list)
	data, _ := json.Marshal(list)
	if os.MkdirAll(DataDir(), 0o700) == nil {
		writeFileAtomic(f, data, 0o600) // best effort: the process still knows
	}
}

// knownHostsFile is where earlier versions recorded hosts on first use. It
// is still read, but new keys are accepted per site (Site.TrustedHostKey).
func knownHostsFile() string { return filepath.Join(DataDir(), "known_hosts") }

func knownHostsFiles() []string {
	files := []string{}
	for _, p := range []string{knownHostsFile(), filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")} {
		if _, err := os.Stat(p); err == nil {
			files = append(files, p)
		}
	}
	return files
}

// HostKeyInfo describes an SSH host key the user has not accepted yet.
type HostKeyInfo struct {
	Host        string `json:"host"`
	KeyType     string `json:"keyType"`
	Fingerprint string `json:"fingerprint"` // "SHA256:…"
	Changed     bool   `json:"changed"`     // a different key was known for this host
	Reason      string `json:"reason"`
}

// HostKeyError stops an SFTP connection until the user accepts the key.
type HostKeyError struct{ Info HostKeyInfo }

func (e *HostKeyError) Error() string {
	b, _ := json.Marshal(e.Info)
	return "HOSTKEY_UNTRUSTED:" + string(b)
}

const HostKeyHint = "the server's SSH host key is not trusted yet: open the site in the FTPort app to review and accept it"

// TrustedKey is how an accepted host key is stored on a site.
func TrustedKey(keyType, fingerprint string) string { return keyType + " " + fingerprint }

// hostKeyCallback accepts the key the user accepted for this site, or one
// listed in known_hosts (~/.ssh/known_hosts and FTPort's own). Anything else
// stops with a HostKeyError, so the app can show the fingerprint and ask, as
// it does for FTPS certificates. A known_hosts file that cannot be parsed is
// skipped: its hosts count as unknown and are asked about, never accepted.
// A key marked @revoked in any of the files is refused, even if it was
// accepted for the site or another file lists it.
func hostKeyCallback(s *Site) ssh.HostKeyCallback {
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		fp := ssh.FingerprintSHA256(key)
		var checks []error // one per readable known_hosts file
		for _, f := range knownHostsFiles() {
			cb, err := knownhosts.New(f)
			if err != nil {
				continue
			}
			err = cb(host, remote, key)
			var re *knownhosts.RevokedError
			if errors.As(err, &re) {
				return fmt.Errorf("la chiave del server %s è revocata in %s", host, f)
			}
			checks = append(checks, err)
		}
		if s.TrustedHostKey == TrustedKey(key.Type(), fp) {
			return nil
		}
		known := false
		for _, err := range checks {
			if err == nil {
				return nil
			}
			var ke *knownhosts.KeyError
			if errors.As(err, &ke) && len(ke.Want) > 0 {
				known = true
			}
		}
		info := HostKeyInfo{Host: host, KeyType: key.Type(), Fingerprint: fp, Changed: known || s.TrustedHostKey != ""}
		if info.Changed {
			info.Reason = "ATTENZIONE: la chiave del server è diversa da quella conosciuta. Succede se il server è stato reinstallato o cambiato, ma anche se qualcuno si sta intromettendo nella connessione"
		} else {
			info.Reason = "prima connessione a questo server: controlla che l'impronta sia quella del tuo hosting"
		}
		return &HostKeyError{info}
	}
}

// probeKey matches no known key: checking it against known_hosts makes the
// library list the keys it knows for a host.
type probeKey struct{}

func (probeKey) Type() string                        { return "ftport-probe" }
func (probeKey) Marshal() []byte                     { return []byte("ftport-probe") }
func (probeKey) Verify([]byte, *ssh.Signature) error { return errors.New("probe key") }

// hostKeyAlgorithms lists the algorithms of the host keys already known for
// addr, so the server presents one of those rather than another type, which
// would look like a changed key. Nil when none is known.
func hostKeyAlgorithms(s *Site, addr string, port int) []string {
	types := map[string]bool{}
	if t, _, ok := strings.Cut(s.TrustedHostKey, " "); ok {
		types[t] = true
	}
	remote := &net.TCPAddr{IP: net.IPv4zero, Port: port}
	for _, f := range knownHostsFiles() {
		cb, err := knownhosts.New(f)
		if err != nil {
			continue
		}
		var ke *knownhosts.KeyError
		if errors.As(cb(addr, remote, probeKey{}), &ke) {
			for _, k := range ke.Want {
				types[k.Key.Type()] = true
			}
		}
	}
	if types[ssh.KeyAlgoRSA] { // an RSA key is signed with SHA-2 nowadays
		types[ssh.KeyAlgoRSASHA512], types[ssh.KeyAlgoRSASHA256] = true, true
	}
	var out []string
	for _, a := range ssh.SupportedAlgorithms().HostKeys {
		if types[a] && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// passwordAnswers answers keyboard-interactive prompts with the password,
// but not prompts for a one-time code or other visible input: the password
// would end up in a 2FA field. Such a prompt sets *other.
func passwordAnswers(pass string, other *bool) ssh.KeyboardInteractiveChallenge {
	return func(user, instr string, qs []string, echos []bool) ([]string, error) {
		ans := make([]string, len(qs))
		for i, q := range qs {
			if (i < len(echos) && echos[i]) || looksLikeOTP(q) {
				*other = true
				return nil, errors.New("prompt is not a password")
			}
			ans[i] = pass
		}
		return ans, nil
	}
}

func looksLikeOTP(q string) bool {
	q = strings.ToLower(q)
	for _, w := range []string{"code", "codice", "verification", "verifica", "token", "otp", "one-time", "2fa", "authenticator"} {
		if strings.Contains(q, w) {
			return true
		}
	}
	return false
}

func dialSFTP(s *Site, pass string) (Client, error) {
	port := s.Port
	if port == 0 {
		port = 22
	}
	var auths []ssh.AuthMethod
	// the key file counts only with key authentication: a site switched to
	// password or agent keeps it in its settings (the form sends it even
	// when hidden), and reading it would turn the password into a passphrase
	keyFile := ""
	if s.Auth == AuthKey {
		keyFile = s.KeyFile
	}
	// keyErr is a key that needs a passphrase we do not have (or that is
	// wrong): the agent may still hold the key, else the app asks for it
	var keyErr error
	if keyFile != "" {
		kf := ExpandHome(keyFile)
		data, err := os.ReadFile(kf)
		if err != nil {
			return nil, fmt.Errorf("reading key file: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(data)
		var pm *ssh.PassphraseMissingError
		if errors.As(err, &pm) {
			pp, _ := GetPassword(s.ID + ".passphrase")
			if pp == "" {
				pp = pass // the site's password field is the key's passphrase
			}
			if pp == "" {
				keyErr = fmt.Errorf("%w: la chiave %s è protetta da una passphrase", ErrNeedsSecret, filepath.Base(kf))
			} else if signer, err = ssh.ParsePrivateKeyWithPassphrase(data, []byte(pp)); err != nil {
				keyErr = fmt.Errorf("%w: passphrase della chiave %s non valida", ErrNeedsSecret, filepath.Base(kf))
			}
			err = nil
		}
		if err != nil {
			return nil, fmt.Errorf("parsing key file: %w", err)
		}
		if keyErr == nil {
			auths = append(auths, ssh.PublicKeys(signer))
		}
	}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" && (s.Auth == AuthAgent || s.Auth == AuthKey) {
		if conn, err := net.Dial("unix", sock); err == nil {
			defer conn.Close() // only needed while authenticating
			auths = append(auths, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
		}
	}
	if keyErr != nil && len(auths) == 0 {
		return nil, keyErr
	}
	otherPrompt := false
	// with a key file the password is its passphrase: it is never sent to
	// the server as a login password
	if pass != "" && keyFile == "" {
		auths = append(auths, ssh.Password(pass), ssh.KeyboardInteractive(passwordAnswers(pass, &otherPrompt)))
	}
	addr := net.JoinHostPort(s.Host, strconv.Itoa(port))
	cfg := &ssh.ClientConfig{
		User:              s.User,
		Auth:              auths,
		HostKeyCallback:   hostKeyCallback(s),
		HostKeyAlgorithms: hostKeyAlgorithms(s, addr, port),
		Timeout:           20 * time.Second,
	}
	sc, err := ssh.Dial("tcp", addr, cfg)
	if err != nil && cfg.HostKeyAlgorithms != nil && strings.Contains(err.Error(), "no common algorithm for host key") {
		// the server no longer has a key of the types we know: let it
		// choose, the callback will report the key as changed
		cfg.HostKeyAlgorithms = nil
		sc, err = ssh.Dial("tcp", addr, cfg)
	}
	if err != nil {
		var he *HostKeyError
		if errors.As(err, &he) {
			return nil, he
		}
		if otherPrompt {
			return nil, errors.New("il server chiede un codice di verifica (autenticazione a due fattori) oltre alla password: FTPort non lo supporta, usa una chiave SSH")
		}
		if keyErr != nil && strings.Contains(err.Error(), "unable to authenticate") {
			return nil, keyErr // the agent did not have the key either
		}
		if keyFile != "" && strings.Contains(err.Error(), "ssh: unable to authenticate") {
			// the key was refused: asking for a password would not help
			return nil, errors.New(strings.Replace(err.Error(), "ssh: unable to authenticate", "il server ha rifiutato la chiave SSH", 1))
		}
		return nil, err
	}
	c, err := sftp.NewClient(sc, sftp.UseConcurrentWrites(true))
	if err != nil {
		sc.Close()
		return nil, err
	}
	home, _ := c.Getwd()
	if home == "" {
		home = "/"
	}
	return &sftpClient{ssh: sc, c: c, home: home, server: ServerOf(s)}, nil
}

func fiToEntry(dir string, fi os.FileInfo) Entry {
	return Entry{
		Name:    fi.Name(),
		Path:    path.Join(dir, fi.Name()),
		IsDir:   fi.IsDir(),
		IsLink:  fi.Mode()&os.ModeSymlink != 0,
		Size:    fi.Size(),
		ModTime: fi.ModTime(),
		Mode:    lsMode(fi.Mode()),
	}
}

// lsMode writes a mode as ls does ("-rwxr-sr-x"), special bits included:
// parseMode reads them back when a replaced file's permissions are copied.
func lsMode(m os.FileMode) string {
	b := []byte(m.Perm().String())
	set := func(i int, on bool) {
		if on {
			if b[i] == 'x' {
				b[i] = "sst"[i/3-1]
			} else {
				b[i] = "SST"[i/3-1]
			}
		}
	}
	set(3, m&os.ModeSetuid != 0)
	set(6, m&os.ModeSetgid != 0)
	set(9, m&os.ModeSticky != 0)
	return string(b)
}

func (c *sftpClient) Home() string { return c.home }

func (c *sftpClient) List(dir string) ([]Entry, error) {
	fis, err := c.c.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(fis))
	for _, fi := range fis {
		e := fiToEntry(dir, fi)
		if e.IsLink {
			if st, err := c.c.Stat(e.Path); err == nil && st.IsDir() {
				e.IsDir = true
			}
		}
		out = append(out, e)
	}
	sortEntries(out)
	return out, nil
}

// Lstat describes p without following it if it is a symlink; a link to a
// folder has IsDir set, as in List.
func (c *sftpClient) Lstat(p string) (Entry, error) {
	fi, err := c.c.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound)
		}
		return Entry{}, err
	}
	e := fiToEntry(path.Dir(p), fi)
	e.Path = path.Clean(p)
	if e.IsLink {
		if st, err := c.c.Stat(p); err == nil && st.IsDir() {
			e.IsDir = true
		}
	}
	return e, nil
}

func (c *sftpClient) Stat(p string) (Entry, error) {
	fi, err := c.c.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound)
		}
		return Entry{}, err
	}
	e := fiToEntry(path.Dir(p), fi)
	e.Path = path.Clean(p)
	return e, nil
}

func (c *sftpClient) Retrieve(p string, w io.Writer) error {
	f, err := c.c.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteTo(w)
	return err
}

func (c *sftpClient) Store(p string, r io.Reader) error {
	f, err := c.c.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	_, err = f.ReadFrom(r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (c *sftpClient) Mkdir(p string) error     { return c.c.Mkdir(p) }
func (c *sftpClient) Remove(p string) error    { return c.c.Remove(p) }
func (c *sftpClient) RemoveDir(p string) error { return c.c.RemoveDirectory(p) }
func (c *sftpClient) Rename(a, b string) error {
	if err := c.c.PosixRename(a, b); err != nil {
		return c.c.Rename(a, b)
	}
	return nil
}
func (c *sftpClient) Replace(tmp, target string) error {
	if err := c.c.PosixRename(tmp, target); err == nil {
		return nil
	}
	err := c.c.Rename(tmp, target)
	if err == nil {
		return nil
	}
	isDir := func(p string) bool { st, err := c.c.Stat(p); return err == nil && st.IsDir() }
	return replaceAside(c.c.Rename, c.c.Remove, isDir, tmp, target, err)
}

func (c *sftpClient) SetModTime(p string, t time.Time) error {
	err := c.c.Chtimes(p, t, t)
	if err != nil {
		c.inexact.Store(true)
	}
	if !errors.Is(err, sftp.ErrSSHFxConnectionLost) { // an answer of the server
		rememberTimes(c.server, err != nil)
	}
	return err
}

func (c *sftpClient) Chmod(p string, m uint32) error { return c.c.Chmod(p, os.FileMode(m)) }
func (c *sftpClient) Close() error {
	c.c.Close()
	return c.ssh.Close()
}

// ExpandHome turns a leading ~ into the home folder: paths typed as ~/x
// would otherwise be relative to wherever the app or CLI runs.
func ExpandHome(p string) string {
	if p == "~" {
		return os.Getenv("HOME")
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(os.Getenv("HOME"), p[2:])
	}
	return p
}
