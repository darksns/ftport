package core

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/jlaffaye/ftp"
)

type ftpClient struct {
	mu      sync.Mutex
	conn    *ftp.ServerConn
	home    string
	chmodOK int // SITE CHMOD: 0 not tried yet, 1 works, -1 does not
	// plainList is set when the server does not understand "LIST -a",
	// used without MLSD to see hidden files (.htaccess, .env)
	plainList bool
}

// control returns the library's control connection. jlaffaye/ftp has no
// public way to send commands such as SITE CHMOD or to read permissions, so
// we reach for its unexported field. If a library update changes it we get
// nil and fall back to what the library offers (TestFTPControlConn notices).
func control(sc *ftp.ServerConn) *textproto.Conn {
	v := reflect.ValueOf(sc).Elem().FieldByName("conn")
	if !v.IsValid() || v.Type() != reflect.TypeFor[*textproto.Conn]() {
		return nil
	}
	return *(**textproto.Conn)(unsafe.Pointer(v.UnsafeAddr()))
}

// raw sends a command on the control connection and reads a 2xx reply.
// Callers hold c.mu.
func (c *ftpClient) raw(format string, args ...any) (string, error) {
	for _, a := range args {
		if s, ok := a.(string); ok && strings.ContainsAny(s, "\r\n") {
			return "", errors.New("nome non valido")
		}
	}
	tc := control(c.conn)
	if tc == nil {
		return "", errors.New("comando FTP non disponibile")
	}
	if _, err := tc.Cmd(format, args...); err != nil {
		return "", err
	}
	_, msg, err := tc.ReadResponse(2)
	return msg, err
}

// ModeOf reads a file's permissions: from the UNIX.mode fact of MLST or, on
// servers without it, from the ls-style line STAT returns.
func (c *ftpClient) ModeOf(p string) (uint32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn.IsTimePreciseInList() {
		if msg, err := c.raw("MLST %s", p); err == nil {
			if m, ok := mlstMode(msg); ok {
				return m, true
			}
		}
	}
	if msg, err := c.raw("STAT %s", p); err == nil {
		for _, line := range strings.Split(msg, "\n") {
			if f := strings.Fields(line); len(f) > 0 {
				if m, ok := parseMode(f[0]); ok {
					return m, true
				}
			}
		}
	}
	return 0, false
}

func mlstMode(msg string) (uint32, bool) {
	for _, line := range strings.Split(msg, "\n") {
		for _, fact := range strings.Split(line, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(fact), "=")
			if !ok || !strings.EqualFold(k, "unix.mode") {
				continue
			}
			if m, err := strconv.ParseUint(v, 8, 32); err == nil {
				return uint32(m) & 0o7777, true
			}
		}
	}
	return 0, false
}

// CanChmod reports whether the server accepts SITE CHMOD. It is tried once
// per connection, on p with the mode it already has, so nothing changes.
func (c *ftpClient) CanChmod(p string, mode uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chmodOK == 0 {
		c.chmodOK = -1
		if _, err := c.raw("SITE CHMOD %o %s", mode&0o7777, p); err == nil {
			c.chmodOK = 1
		}
	}
	return c.chmodOK == 1
}

// ErrKeyAuthFTP refuses SSH key or agent authentication on an FTP or FTPS
// site: the secret saved for such a site is a key's passphrase (or meant
// for SSH), and FTP would send it to the server as the login password, in
// clear on plain FTP.
var ErrKeyAuthFTP = errors.New("l'accesso con chiave SSH o agent SSH vale solo per SFTP: per FTP e FTPS scegli la password nelle impostazioni del sito")

func dialFTP(s *Site, pass string) (Client, error) {
	if s.Auth == AuthKey || s.Auth == AuthAgent {
		return nil, ErrKeyAuthFTP
	}
	port := s.Port
	if port == 0 {
		port = 21
		if s.Protocol == ProtoFTPSImplicit {
			port = 990
		}
	}
	addr := net.JoinHostPort(s.Host, strconv.Itoa(port))
	opts := []ftp.DialOption{ftp.DialWithTimeout(20 * time.Second)}
	tlsConf := tlsConfig(s)
	switch s.Protocol {
	case ProtoFTPS:
		opts = append(opts, ftp.DialWithExplicitTLS(tlsConf))
	case ProtoFTPSImplicit:
		opts = append(opts, ftp.DialWithTLS(tlsConf))
	}
	if s.DisableEPSV {
		opts = append(opts, ftp.DialWithDisabledEPSV(true))
	}
	conn, err := ftp.Dial(addr, opts...)
	if err != nil {
		var ce *CertError
		if errors.As(err, &ce) {
			return nil, ce
		}
		return nil, err
	}
	user := s.User
	if s.Auth == AuthAnonymous || user == "" {
		user, pass = "anonymous", "anonymous@"
	}
	if err := conn.Login(user, pass); err != nil {
		conn.Quit()
		return nil, err
	}
	home, _ := conn.CurrentDir()
	if home == "" {
		home = "/"
	}
	return &ftpClient{conn: conn, home: home}, nil
}

func (c *ftpClient) Home() string { return c.home }

func toEntry(dir string, e *ftp.Entry) Entry {
	return Entry{
		Name:    e.Name,
		Path:    path.Join(dir, e.Name),
		IsDir:   e.Type == ftp.EntryTypeFolder,
		IsLink:  e.Type == ftp.EntryTypeLink,
		Size:    int64(e.Size),
		ModTime: e.Time,
	}
}

func (c *ftpClient) List(dir string) ([]Entry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	list, err := c.list(dir)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(list))
	for _, e := range list {
		if e.Name == "." || e.Name == ".." {
			continue
		}
		en := toEntry(dir, e)
		if en.IsLink && c.linkIsDir(en.Path) {
			en.IsDir = true // as SFTP lists it: a folder you can open, still a link
		}
		out = append(out, en)
	}
	sortEntries(out)
	return out, nil
}

// list reads dir. MLSD lists every file; without it LIST is sent with -a,
// since servers such as vsftpd leave out names starting with a dot: an
// unlisted .htaccess would look missing, and a new file, a sync or a rename
// would then replace it. A server that does not understand -a answers with
// an error or with nothing at all; plain LIST is used from then on. The
// library's own option for -a would give up MLSD, so the flag goes in the
// path. Callers hold c.mu.
func (c *ftpClient) list(dir string) ([]*ftp.Entry, error) {
	if c.conn.IsTimePreciseInList() || c.plainList || strings.HasPrefix(dir, "-") {
		return c.conn.List(dir)
	}
	list, err := c.conn.List(strings.TrimSpace("-a " + dir))
	var te *textproto.Error
	if err != nil && !(errors.As(err, &te) && te.Code >= 500) {
		return nil, err // a connection problem, not the option
	}
	if err == nil && len(dotless(list)) > 0 {
		return list, nil
	}
	plain, perr := c.conn.List(dir)
	if perr != nil {
		if err != nil {
			return nil, perr
		}
		return list, nil // empty with -a, unreadable without: keep -a
	}
	if err != nil || len(dotless(plain)) > 0 {
		c.plainList = true
	}
	return plain, nil
}

// dotless leaves out the "." and ".." entries of a listing.
func dotless(list []*ftp.Entry) []*ftp.Entry {
	out := list[:0:0]
	for _, e := range list {
		if e.Name != "." && e.Name != ".." {
			out = append(out, e)
		}
	}
	return out
}

// linkIsDir reports whether a symlink listed by LIST points to a folder: it
// does if we can change into it. Without this a link such as www ->
// public_html looks like a file that cannot be downloaded or opened.
// Callers hold c.mu.
func (c *ftpClient) linkIsDir(p string) bool {
	cur, err := c.conn.CurrentDir()
	if err != nil || c.conn.ChangeDir(p) != nil {
		return false
	}
	c.conn.ChangeDir(cur)
	return true
}

func (c *ftpClient) Stat(p string) (Entry, error) {
	p = path.Clean(p)
	if p == "/" {
		return Entry{Name: "/", Path: "/", IsDir: true}, nil
	}
	c.mu.Lock()
	e, err := c.conn.GetEntry(p)
	if err == nil && e != nil {
		en := toEntry(path.Dir(p), e)
		en.Name, en.Path = path.Base(p), p
		if en.IsLink {
			c.follow(&en)
		}
		c.mu.Unlock()
		return en, nil
	}
	c.mu.Unlock()
	// Fallback for servers without MLST: list the parent.
	items, lerr := c.List(path.Dir(p))
	if lerr != nil {
		var te *textproto.Error
		if errors.As(lerr, &te) && te.Code == ftp.StatusFileUnavailable {
			return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound) // the parent is missing too
		}
		return Entry{}, lerr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, it := range items {
		if it.Name == path.Base(p) {
			if it.IsLink {
				c.follow(&it)
			}
			return it, nil
		}
	}
	// not listed: a hidden file of a server that does not list them, found
	// by asking for its size, or a hidden folder we can change into
	en := Entry{Name: path.Base(p), Path: p}
	if size, err := c.conn.FileSize(p); err == nil {
		en.Size = size
		if c.conn.IsGetTimeSupported() {
			en.ModTime, _ = c.conn.GetTime(p)
		}
		return en, nil
	}
	if c.linkIsDir(p) {
		en.IsDir = true
		return en, nil
	}
	return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound)
}

// follow describes what the link e points to, as Stat does on SFTP: a folder
// if we can change into it, else the size and date of the file, which SIZE
// and MDTM read through the link (listings give the link's own, the length
// of the path it points to). Callers hold c.mu.
func (c *ftpClient) follow(e *Entry) {
	if e.IsDir || c.linkIsDir(e.Path) {
		e.IsDir = true
		return
	}
	if size, err := c.conn.FileSize(e.Path); err == nil {
		e.Size = size
	}
	if c.conn.IsGetTimeSupported() {
		if t, err := c.conn.GetTime(e.Path); err == nil {
			e.ModTime = t
		}
	}
}

func (c *ftpClient) Retrieve(p string, w io.Writer) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, err := c.conn.Retr(p)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	cerr := r.Close()
	if err != nil {
		return err
	}
	return cerr
}

func (c *ftpClient) Store(p string, r io.Reader) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.Stor(p, r)
}

func (c *ftpClient) Mkdir(p string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.MakeDir(p)
}
func (c *ftpClient) Remove(p string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.Delete(p)
}
func (c *ftpClient) RemoveDir(p string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.RemoveDir(p)
}
func (c *ftpClient) Rename(a, b string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.Rename(a, b)
}
func (c *ftpClient) Replace(tmp, target string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.conn.Rename(tmp, target)
	if err == nil {
		return nil
	}
	// some servers refuse to rename over an existing file
	return replaceAside(c.conn.Rename, c.conn.Delete, c.linkIsDir, tmp, target, err)
}

func (c *ftpClient) SetModTime(p string, t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.conn.IsTimePreciseInList() {
		// without MLSD the listing gives the time to the minute at best:
		// a time set here would be listed up to a minute earlier than the
		// local file's, and with inexact times (needsTransfer) the file
		// would look newer here and be uploaded again at every sync. It
		// keeps the upload time instead, which is what that rule expects.
		return errors.New("times are not listed exactly: not set")
	}
	if !c.conn.IsSetTimeSupported() {
		return errors.New("MFMT not supported")
	}
	return c.conn.SetTime(p, t)
}

// ExactTimes is true when the server lists times to the second (MLSD) and
// lets us set them after an upload (MFMT).
func (c *ftpClient) ExactTimes() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.IsTimePreciseInList() && c.conn.IsSetTimeSupported()
}

func (c *ftpClient) Chmod(p string, mode uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.raw("SITE CHMOD %o %s", mode&0o7777, p)
	return err
}
func (c *ftpClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.Quit()
}
