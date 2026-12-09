package core

import (
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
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
	ErrIsDir       = errors.New("è una cartella: un file non può prenderne il posto")
	ErrNeedsSecret = errors.New("password required: run `ftport sites set-password <site>`")
)

// Connect opens a client for a site. The password comes from the Keychain
// unless override is non-empty.
func Connect(s *Site, override string) (Client, error) {
	pass := override
	if pass == "" && s.Auth == AuthAsk {
		// "ask every time": a password left in the Keychain from before is
		// not used
		return nil, ErrNeedsSecret
	}
	if pass == "" {
		var err error
		pass, err = GetPassword(s.ID)
		// key and agent sites may have one saved too (the key's passphrase,
		// a password to fall back on), but do not need it
		if err != nil && s.Auth != AuthAnonymous && s.Auth != AuthKey && s.Auth != AuthAgent {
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
	absoluteRemotePath(s, c.Home())
	return newGuarded(c, s), nil
}

// absoluteRemotePath turns a remote path typed relative to the login folder
// ("public_html") into the absolute one ("/home/u/public_html"), in s and in
// the saved site. With a relative root the app's breadcrumbs and Up lead to
// the wrong folders, a file reached from the root and the same file reached
// by its absolute path are two files for the history and the editor, and a
// restore from the site's history wrote to "/public_html/…".
func absoluteRemotePath(s *Site, home string) {
	rel := s.RemotePath
	if rel == "" || strings.HasPrefix(rel, "/") || !strings.HasPrefix(home, "/") {
		return
	}
	s.RemotePath = path.Join(home, rel)
	if s.ID == "" {
		return
	}
	Update(func(st *Store) error {
		if x, err := st.Find(s.ID); err == nil && x.RemotePath == rel {
			x.RemotePath = s.RemotePath
		}
		return nil
	})
}

// guarded enforces per-site permissions (read-only / no-delete) and drops
// listed names that are not safe to use as a path component. The site can be
// swapped while the connection is in use (Refresh), so it is held atomically.
type guarded struct {
	Client
	cur atomic.Pointer[Site]
}

func newGuarded(c Client, s *Site) *guarded {
	g := &guarded{Client: c}
	cp := *s
	g.cur.Store(&cp)
	return g
}

func (g *guarded) site() *Site { return g.cur.Load() }

// connKey keeps the settings a connection was opened with: when one of them
// changes, the connection belongs to another server or another trust
// decision and cannot be reused.
// ServerOf names the account a site logs into: protocol, host, port and
// user. Work started on one account (an open edit, a session password) must
// not carry over when the site is changed to point at another.
func ServerOf(s *Site) string {
	port := s.Port
	if port == 0 {
		switch s.Protocol {
		case ProtoSFTP:
			port = 22
		case ProtoFTPSImplicit:
			port = 990
		default:
			port = 21
		}
	}
	return fmt.Sprintf("%s|%s|%d|%s", s.Protocol, strings.ToLower(strings.TrimSuffix(s.Host, ".")), port, s.User)
}

func connKey(s Site) Site {
	return Site{ID: s.ID, Protocol: s.Protocol, Host: s.Host, Port: s.Port, User: s.User, Auth: s.Auth,
		KeyFile: s.KeyFile, InsecureTLS: s.InsecureTLS, TrustedCert: s.TrustedCert, DisableEPSV: s.DisableEPSV,
		TrustedHostKey: s.TrustedHostKey}
}

// Refresh brings a kept connection up to date with the site as it is saved
// now. It returns false when the connection must be replaced (the site points
// to another server or connects differently); otherwise the current
// read-only / no-delete settings apply to the connection from now on, so a
// site protected meanwhile (in the app or with the CLI) is protected at once.
func Refresh(c Client, s *Site) bool {
	g, ok := c.(*guarded)
	if !ok {
		return true
	}
	if connKey(*g.site()) != connKey(*s) {
		return false
	}
	cp := *s
	g.cur.Store(&cp)
	return true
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
	if g.site().ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Store(p, r)
}
func (g *guarded) Mkdir(p string) error {
	if g.site().ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Mkdir(p)
}
func (g *guarded) Rename(a, b string) error {
	if g.site().ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Rename(a, b)
}
func (g *guarded) Replace(a, b string) error {
	if g.site().ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Replace(a, b)
}
func (g *guarded) SetModTime(p string, t time.Time) error {
	if g.site().ReadOnly {
		return ErrReadOnly
	}
	return g.Client.SetModTime(p, t)
}
func (g *guarded) Chmod(p string, m uint32) error {
	if g.site().ReadOnly {
		return ErrReadOnly
	}
	return g.Client.Chmod(p, m)
}
func (g *guarded) Remove(p string) error {
	if g.site().ReadOnly {
		return ErrReadOnly
	}
	if g.site().NoDelete {
		return ErrNoDelete
	}
	return g.Client.Remove(p)
}
func (g *guarded) RemoveDir(p string) error {
	if g.site().ReadOnly {
		return ErrReadOnly
	}
	if g.site().NoDelete {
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
	// not listed: a hidden file on a server whose LIST leaves them out.
	// Only the server saying it is not there makes it missing, or an
	// existing file would be replaced as new (losing its permissions).
	return c.Stat(p)
}

// Existing is what a file written to p replaces: its Lstat entry (a symlink
// is written through, not replaced), nil if nothing is there. Any other
// error stops the write: taken as "new", an existing file would be replaced
// by a copy with the server's default permissions.
func Existing(c Client, p string) (*Entry, error) {
	e, err := Lstat(c, p)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// RemoveAll deletes a file or a directory tree. A symlink is removed itself
// and never followed: following one to a folder would delete the files of
// that folder, which lives elsewhere (a shared uploads folder, public_html
// behind www).
// The deletion is recorded in the site's history.
func RemoveAll(c Client, p string) error {
	if err := removeAll(c, p); err != nil {
		return err
	}
	recordDelete(c, p)
	return nil
}

// removeAll is RemoveAll without recording, for callers that record
// deletions together (a sync).
func removeAll(c Client, p string) error {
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
func replaceAside(rename func(from, to string) error, remove func(string) error, isDir func(string) bool, tmp, target string, first error) error {
	if isDir(target) {
		// never move a folder aside to put a file in its place: the site
		// would lose the folder, and remove may even delete it
		return fmt.Errorf("%s: %w", target, ErrIsDir)
	}
	old := sideName(target, "old")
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

// sideName names a temporary ("part") or set-aside ("old") copy of target in
// the same folder: hidden, with a random part nobody can guess, and with
// target's extension kept last. A copy left behind (a dropped connection, a
// delete the server refused) is then treated by the web server like target
// itself: a .php runs instead of being served as text with its passwords,
// and a .htaccess copy stays protected as .ht*.
func sideName(target, kind string) string {
	return path.Join(path.Dir(target), sideBase(path.Base(target), kind))
}

// maxName is the longest file name most file systems accept, in bytes.
const maxName = 255

// sideBase is the name part of sideName. The stem is shortened when needed,
// so a copy of a file with a very long name still fits in maxName.
func sideBase(base, kind string) string {
	ext := path.Ext(base)
	if ext == base || len(ext) > 32 { // ".htaccess", or not really an extension
		ext = ""
	}
	stem := strings.TrimPrefix(strings.TrimSuffix(base, ext), ".")
	mid := ".ftport-" + kind + "-" + NewID()
	if over := 1 + len(stem) + len(mid) + len(ext) - maxName; over > 0 {
		stem = cutUTF8(stem, len(stem)-over)
	}
	return "." + stem + mid + ext
}

// cutUTF8 shortens s to at most n bytes without splitting a character.
func cutUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// isSideName reports whether name is a copy made by sideName, or by earlier
// versions (".name.xxxxxx.ftport.part" / ".ftport-old").
func isSideName(name string) bool {
	if !strings.HasPrefix(name, ".") {
		return false
	}
	return strings.Contains(name, ".ftport-part-") || strings.Contains(name, ".ftport-old-") ||
		strings.HasSuffix(name, ".ftport.part") || strings.HasSuffix(name, ".ftport-old")
}

// Exists reports whether p exists, so that creating p would replace
// something. The exact name in the parent listing counts, and so does a Stat
// that finds p: some servers leave hidden files out of the listing (vsftpd),
// and on case-insensitive servers (IIS) "Index.php" is the existing
// "index.php".
func Exists(c Client, p string) (bool, error) { return existsBesides(c, p, "") }

// RenameTaken reports whether renaming from to to would replace something.
// Changing only the case of a name on a case-insensitive server finds from
// itself under the new name: that does not count.
func RenameTaken(c Client, from, to string) (bool, error) { return existsBesides(c, to, from) }

func existsBesides(c Client, p, self string) (bool, error) {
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
	if self != "" {
		self = path.Clean(self)
		if path.Dir(self) == path.Dir(p) && strings.EqualFold(path.Base(self), path.Base(p)) {
			return false, nil
		}
	}
	if _, err := c.Stat(p); err == nil {
		return true, nil
	} else if !errors.Is(err, ErrNotFound) {
		return false, err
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
