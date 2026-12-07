package core

import (
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"
)

// Entry is a remote file or directory.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"isDir"`
	IsLink  bool      `json:"isLink,omitempty"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	Mode    string    `json:"mode,omitempty"`
}

// Client is the protocol-independent remote filesystem.
type Client interface {
	List(dir string) ([]Entry, error)
	Stat(p string) (Entry, error)
	Retrieve(p string, w io.Writer) error
	Store(p string, r io.Reader) error
	Mkdir(p string) error
	Remove(p string) error
	RemoveDir(p string) error
	Rename(from, to string) error
	Chmod(p string, mode uint32) error
	// Replace renames tmp over target, replacing it if it exists.
	Replace(tmp, target string) error
	// SetModTime sets a file's modification time when the server allows it.
	SetModTime(p string, t time.Time) error
	Home() string
	Close() error
}

var (
	ErrReadOnly    = errors.New("site is read-only")
	ErrNoDelete    = errors.New("deleting is disabled for this site")
	ErrNotFound    = errors.New("not found")
	ErrNeedsSecret = errors.New("password required: run `ftport sites set-password <site>`")
)

// Connect opens a client for a site. The password comes from the Keychain
// unless override is non-empty.
func Connect(s *Site, override string) (Client, error) {
	pass := override
	if pass == "" && s.Auth != AuthKey && s.Auth != AuthAgent {
		var err error
		pass, err = GetPassword(s.ID)
		if err != nil && s.Auth != AuthAnonymous {
			return nil, ErrNeedsSecret
		}
	}
	var c Client
	var err error
	switch s.Protocol {
	case ProtoSFTP:
		c, err = dialSFTP(s, pass)
	case ProtoFTP, ProtoFTPS, ProtoFTPSImplicit:
		c, err = dialFTP(s, pass)
	default:
		return nil, fmt.Errorf("unsupported protocol %q", s.Protocol)
	}
	if err != nil {
		return nil, err
	}
	return &guarded{Client: c, site: s}, nil
}

// guarded enforces per-site permissions (read-only / no-delete).
type guarded struct {
	Client
	site *Site
}

func (g *guarded) Store(p string, r io.Reader) error {
	if g.site.ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Store(p, r)
}
func (g *guarded) Mkdir(p string) error {
	if g.site.ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Mkdir(p)
}
func (g *guarded) Rename(a, b string) error {
	if g.site.ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Rename(a, b)
}
func (g *guarded) Replace(a, b string) error {
	if g.site.ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Replace(a, b)
}
func (g *guarded) SetModTime(p string, t time.Time) error {
	if g.site.ReadOnly {
		return ErrReadOnly
	}
	return g.Client.SetModTime(p, t)
}
func (g *guarded) Chmod(p string, m uint32) error {
	if g.site.ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Chmod(p, m)
}
func (g *guarded) Remove(p string) error {
	if g.site.ReadOnly {
		return ErrReadOnly
	}
	if g.site.NoDelete {
		return ErrNoDelete
	}
	return g.Client.Remove(p)
}
func (g *guarded) RemoveDir(p string) error {
	if g.site.ReadOnly {
		return ErrReadOnly
	}
	if g.site.NoDelete {
		return ErrNoDelete
	}
	return g.Client.RemoveDir(p)
}

// unwrap returns the protocol client under the permission guard.
func unwrap(c Client) Client {
	if g, ok := c.(*guarded); ok {
		return g.Client
	}
	return c
}

// timeKeeper is implemented by clients that can tell whether the modification
// times they list are exact to the second and can be set after an upload.
type timeKeeper interface{ ExactTimes() bool }

// ExactTimes reports whether remote modification times can be compared with
// local ones for equality. Clients that do not say are assumed exact.
func ExactTimes(c Client) bool {
	if t, ok := unwrap(c).(timeKeeper); ok {
		return t.ExactTimes()
	}
	return true
}

// ResolvePath makes p absolute against the site's remote root / home.
func ResolvePath(c Client, s *Site, p string) string {
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	base := s.RemotePath
	if base == "" {
		base = c.Home()
	}
	if p == "" || p == "." {
		return path.Clean(base)
	}
	return path.Clean(path.Join(base, p))
}

// RemoveAll deletes a file or a directory tree.
func RemoveAll(c Client, p string) error {
	e, err := c.Stat(p)
	if err != nil {
		return err
	}
	if !e.IsDir {
		return c.Remove(p)
	}
	items, err := c.List(p)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := RemoveAll(c, it.Path); err != nil {
			return err
		}
	}
	return c.RemoveDir(p)
}

// Exists reports whether p exists. It looks for the exact name in the parent
// listing, because Stat can match case-insensitively on some servers.
func Exists(c Client, p string) (bool, error) {
	p = path.Clean(p)
	if p == "/" {
		return true, nil
	}
	items, err := c.List(path.Dir(p))
	if err != nil {
		return false, err
	}
	for _, it := range items {
		if it.Name == path.Base(p) {
			return true, nil
		}
	}
	return false, nil
}

// MkdirAll creates p and any missing parents.
func MkdirAll(c Client, p string) error {
	p = path.Clean(p)
	if p == "/" || p == "." {
		return nil
	}
	if e, err := c.Stat(p); err == nil {
		if e.IsDir {
			return nil
		}
		return fmt.Errorf("%s exists and is not a directory", p)
	}
	if err := MkdirAll(c, path.Dir(p)); err != nil {
		return err
	}
	return c.Mkdir(p)
}

func sortEntries(es []Entry) {
	sort.Slice(es, func(i, j int) bool {
		if es[i].IsDir != es[j].IsDir {
			return es[i].IsDir
		}
		return strings.ToLower(es[i].Name) < strings.ToLower(es[j].Name)
	})
}
