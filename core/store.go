package core

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/zalando/go-keyring"
)

type Protocol string

const (
	ProtoFTP          Protocol = "ftp"
	ProtoFTPS         Protocol = "ftps"          // explicit TLS (FTPES)
	ProtoFTPSImplicit Protocol = "ftps-implicit" // port 990
	ProtoSFTP         Protocol = "sftp"
)

type AuthType string

const (
	AuthPassword  AuthType = "password"
	AuthKey       AuthType = "key"
	AuthAgent     AuthType = "agent"
	AuthAnonymous AuthType = "anonymous"
	AuthAsk       AuthType = "ask" // password not stored
)

type Site struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Folder         string   `json:"folder,omitempty"` // "Clienti/Farmerbit"
	Protocol       Protocol `json:"protocol"`
	Host           string   `json:"host"`
	Port           int      `json:"port,omitempty"`
	User           string   `json:"user,omitempty"`
	Auth           AuthType `json:"auth,omitempty"`
	KeyFile        string   `json:"keyFile,omitempty"`
	RemotePath     string   `json:"remotePath,omitempty"`
	LocalPath      string   `json:"localPath,omitempty"`
	Notes          string   `json:"notes,omitempty"`
	ReadOnly       bool     `json:"readOnly,omitempty"`
	NoDelete       bool     `json:"noDelete,omitempty"`
	InsecureTLS    bool     `json:"insecureTLS,omitempty"`
	TrustedCert    string   `json:"trustedCert,omitempty"` // sha256 of an accepted certificate
	DisableEPSV    bool     `json:"disableEPSV,omitempty"`
	TrustedHostKey string   `json:"trustedHostKey,omitempty"` // SFTP host key accepted by the user: "type SHA256:…"
	ImportedFrom   string   `json:"importedFrom,omitempty"`
	BackupAsked    bool     `json:"backupAsked,omitempty"` // the first-connect backup folder prompt was shown
	NoHistory      bool     `json:"noHistory,omitempty"`   // versions of its files are not recorded (history.go)
}

// FullPath is "Folder/Name", the human handle of a site.
func (s *Site) FullPath() string {
	if s.Folder == "" {
		return s.Name
	}
	return s.Folder + "/" + s.Name
}

type Store struct {
	Folders []string `json:"folders"`
	Sites   []Site   `json:"sites"`
}

var migrateOnce sync.Once

func DataDir() string {
	if d := os.Getenv("FTPORT_HOME"); d != "" {
		return d
	}
	dir := filepath.Join(os.Getenv("HOME"), "Library", "Application Support", "FTPort")
	// The app used to be called Ponte: move its data over the first time.
	migrateOnce.Do(func() {
		old := filepath.Join(os.Getenv("HOME"), "Library", "Application Support", "Ponte")
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			if _, err := os.Stat(old); err == nil {
				os.Rename(old, dir)
			}
		}
	})
	return dir
}

func storeFile() string { return filepath.Join(DataDir(), "sites.json") }

func NewID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func CleanFolder(f string) string {
	parts := []string{}
	for _, p := range strings.Split(f, "/") {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "/")
}

func LoadStore() (*Store, error) {
	st := &Store{}
	data, err := os.ReadFile(storeFile())
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("sites.json is corrupt: %w", err)
	}
	return st, nil
}

func (st *Store) save() error {
	os.MkdirAll(DataDir(), 0o700)
	st.normalize()
	data, _ := json.MarshalIndent(st, "", "  ")
	tmp := storeFile() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, storeFile())
}

func (st *Store) normalize() {
	set := map[string]bool{}
	for _, f := range st.Folders {
		addFolderChain(set, CleanFolder(f))
	}
	for i := range st.Sites {
		st.Sites[i].Folder = CleanFolder(st.Sites[i].Folder)
		addFolderChain(set, st.Sites[i].Folder)
	}
	st.Folders = st.Folders[:0]
	for f := range set {
		st.Folders = append(st.Folders, f)
	}
	sort.Strings(st.Folders)
	sort.SliceStable(st.Sites, func(i, j int) bool {
		return strings.ToLower(st.Sites[i].FullPath()) < strings.ToLower(st.Sites[j].FullPath())
	})
}

func addFolderChain(set map[string]bool, f string) {
	for f != "" {
		set[f] = true
		i := strings.LastIndex(f, "/")
		if i < 0 {
			return
		}
		f = f[:i]
	}
}

// Update runs fn on the store under an exclusive file lock and saves it.
func Update(fn func(st *Store) error) error {
	os.MkdirAll(DataDir(), 0o700)
	lf, err := os.OpenFile(storeFile()+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
	st, err := LoadStore()
	if err != nil {
		return err
	}
	if err := fn(st); err != nil {
		return err
	}
	return st.save()
}

// Find resolves a site by id, "Folder/Name" or unique name (case-insensitive).
func (st *Store) Find(ref string) (*Site, error) {
	ref = strings.TrimSpace(ref)
	for i := range st.Sites {
		if st.Sites[i].ID == ref {
			return &st.Sites[i], nil
		}
	}
	var matches, full []*Site
	for i := range st.Sites {
		if strings.EqualFold(st.Sites[i].FullPath(), ref) {
			full = append(full, &st.Sites[i])
		}
		if strings.EqualFold(st.Sites[i].Name, ref) {
			matches = append(matches, &st.Sites[i])
		}
	}
	if len(full) > 0 {
		// "Folder/Name" wins over a bare name, but two sites with the same
		// one (an import of the same server twice) are as ambiguous
		matches = full
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		names := []string{}
		for _, m := range matches {
			names = append(names, m.FullPath()+" (id "+m.ID+")")
		}
		return nil, fmt.Errorf("site %q is ambiguous: %s", ref, strings.Join(names, ", "))
	}
	return nil, fmt.Errorf("site %q not found", ref)
}

// ClearTrustIfMoved forgets the accepted certificate and host key when a
// site now points to another server: they belonged to the old one.
func ClearTrustIfMoved(old Site, s *Site) {
	if !strings.EqualFold(old.Host, s.Host) || old.Port != s.Port {
		s.TrustedCert, s.TrustedHostKey = "", ""
	}
}

func (st *Store) Upsert(s Site) *Site {
	if s.ID == "" {
		s.ID = NewID()
	}
	if s.Auth == "" {
		s.Auth = AuthPassword
	}
	s.Folder = CleanFolder(s.Folder)
	s.LocalPath = ExpandHome(strings.TrimSpace(s.LocalPath))
	for i := range st.Sites {
		if st.Sites[i].ID == s.ID {
			ClearTrustIfMoved(st.Sites[i], &s)
			st.Sites[i] = s
			return &st.Sites[i]
		}
	}
	st.Sites = append(st.Sites, s)
	return &st.Sites[len(st.Sites)-1]
}

func (st *Store) Delete(id string) bool {
	for i := range st.Sites {
		if st.Sites[i].ID == id {
			st.Sites = append(st.Sites[:i], st.Sites[i+1:]...)
			DeletePassword(id)
			DeletePassword(id + ".passphrase")
			TrashHistory(id)
			return true
		}
	}
	return false
}

// RenameFolder moves a folder (and everything under it) to a new path.
func (st *Store) RenameFolder(from, to string) {
	from, to = CleanFolder(from), CleanFolder(to)
	re := func(f string) string {
		if f == from {
			return to
		}
		if strings.HasPrefix(f, from+"/") {
			return CleanFolder(to + f[len(from):])
		}
		return f
	}
	for i := range st.Folders {
		st.Folders[i] = re(st.Folders[i])
	}
	for i := range st.Sites {
		st.Sites[i].Folder = re(st.Sites[i].Folder)
	}
}

// DeleteFolder removes an empty folder; with sites inside it fails.
func (st *Store) DeleteFolder(f string) error {
	f = CleanFolder(f)
	for _, s := range st.Sites {
		if s.Folder == f || strings.HasPrefix(s.Folder, f+"/") {
			return fmt.Errorf("folder %q is not empty", f)
		}
	}
	out := st.Folders[:0]
	for _, x := range st.Folders {
		if x != f && !strings.HasPrefix(x, f+"/") {
			out = append(out, x)
		}
	}
	st.Folders = out
	return nil
}

// ---- Keychain ----

const (
	keychainService    = "FTPort"
	oldKeychainService = "Ponte" // the app's former name
)

func GetPassword(id string) (string, error) {
	pw, err := keyring.Get(keychainService, id)
	if err == nil {
		return pw, nil
	}
	// Saved before the rename: move it under the new name.
	old, oerr := keyring.Get(oldKeychainService, id)
	if oerr == nil {
		if keyring.Set(keychainService, id, old) == nil {
			keyring.Delete(oldKeychainService, id)
		}
		return old, nil
	}
	if errors.Is(err, keyring.ErrNotFound) && !errors.Is(oerr, keyring.ErrNotFound) {
		err = oerr // one under the old name may be there but could not be read
	}
	return "", err
}
func SetPassword(id, pw string) error { return keyring.Set(keychainService, id, pw) }
func DeletePassword(id string) {
	keyring.Delete(keychainService, id)
	keyring.Delete(oldKeychainService, id)
}

// HasPassword reports whether a secret may be saved for id. Only "not found"
// means no: a Keychain that cannot be read (locked, access denied, no
// Keychain at all) may still hold one, and callers use the answer to refuse
// changes, such as a new host, that would send a saved password elsewhere.
func HasPassword(id string) bool {
	_, err := GetPassword(id)
	return !errors.Is(err, keyring.ErrNotFound)
}
