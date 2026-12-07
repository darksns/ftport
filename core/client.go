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

// guarded enforces per-site permissions (read-only / no-delete) and drops
// listed names that are not safe to use as a path component.
type guarded struct {
	Client
	site *Site
}

// safeName reports whether a name listed by a server can be joined to a
// path. Names come from the server and are not trusted: one with a slash, or
// "." / "..", would point outside the folder it was listed in, and a download
// would write outside the chosen local folder.
func safeName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\x00")
}

func (g *guarded) List(dir string) ([]Entry, error) {
	list, err := g.Client.List(dir)
	out := list[:0]
	for _, e := range list {
		if safeName(e.Name) {
			out = append(out, e)
		}
	}
	return out, err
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

// linkStater is implemented by clients that can describe a path without
// following a final symlink (SFTP).
type linkStater interface {
	Lstat(p string) (Entry, error)
}

// Lstat describes p itself: if p is a symlink, IsLink is true and the link is
// not followed. Without native support the entry comes from the listing of
// the parent folder, as the user sees it.
func Lstat(c Client, p string) (Entry, error) {
	p = path.Clean(p)
	if p == "/" {
		return Entry{Name: "/", Path: "/", IsDir: true}, nil
	}
	if ls, ok := unwrap(c).(linkStater); ok {
		return ls.Lstat(p)
	}
	items, err := c.List(path.Dir(p))
	if err != nil {
		return c.Stat(p)
	}
	for _, it := range items {
		if it.Name == path.Base(p) {
			return it, nil
		}
	}
	return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound)
}

// RemoveAll deletes a file or a directory tree. A symlink is removed itself
// and never followed: following one to a folder would delete the files of
// that folder, which lives elsewhere (a shared uploads folder, public_html
// behind www).
func RemoveAll(c Client, p string) error {
	e, err := Lstat(c, p)
	if err != nil {
		return err
	}
	return removeEntry(c, e)
}

func removeEntry(c Client, e Entry) error {
	if e.IsLink || !e.IsDir {
		return c.Remove(e.Path)
	}
	items, err := c.List(e.Path)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := removeEntry(c, it); err != nil {
			return err
		}
	}
	return c.RemoveDir(e.Path)
}

// replaceAside renames tmp over target on servers that refuse to rename over
// an existing file. target is moved aside first and put back if tmp cannot
// take its place, so a failure never leaves the site without the file; the
// old copy is deleted only once the new one is in place. first is the error
// of the plain rename, returned when target cannot even be moved aside.
func replaceAside(rename func(from, to string) error, remove func(string) error, tmp, target string, first error) error {
	old := path.Join(path.Dir(target), "."+path.Base(target)+"."+NewID()[:6]+".ftport-old")
	if err := rename(target, old); err != nil {
		return first
	}
	if err := rename(tmp, target); err != nil {
		if rerr := rename(old, target); rerr != nil {
			return fmt.Errorf("%w (il file originale è rimasto in %s)", err, old)
		}
		return err
	}
	remove(old)
	return nil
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
