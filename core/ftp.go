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

func dialFTP(s *Site, pass string) (Client, error) {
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
	list, err := c.conn.List(dir)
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
	c.mu.Unlock()
	if err == nil && e != nil {
		en := toEntry(path.Dir(p), e)
		en.Name, en.Path = path.Base(p), p
		return en, nil
	}
	// Fallback for servers without MLST: list the parent.
	items, lerr := c.List(path.Dir(p))
	if lerr != nil {
		var te *textproto.Error
		if errors.As(lerr, &te) && te.Code == ftp.StatusFileUnavailable {
			return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound) // the parent is missing too
		}
		return Entry{}, lerr
	}
	for _, it := range items {
		if it.Name == path.Base(p) {
			return it, nil
		}
	}
	return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound)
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
	return replaceAside(c.conn.Rename, c.conn.Delete, tmp, target, err)
}

func (c *ftpClient) SetModTime(p string, t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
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
