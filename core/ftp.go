package core

import (
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"strconv"
	"sync"
	"time"

	"github.com/jlaffaye/ftp"
)

type ftpClient struct {
	mu   sync.Mutex
	conn *ftp.ServerConn
	home string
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
		out = append(out, toEntry(dir, e))
	}
	sortEntries(out)
	return out, nil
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
	if err := c.conn.Rename(tmp, target); err != nil {
		// some servers refuse to rename over an existing file
		if derr := c.conn.Delete(target); derr != nil {
			return err
		}
		return c.conn.Rename(tmp, target)
	}
	return nil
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
	return errors.New("chmod is not supported over FTP yet")
}
func (c *ftpClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.Quit()
}
