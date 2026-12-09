package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/textproto"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ftport/core"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the bridge between the web UI and the core package.
type App struct {
	ctx    context.Context
	queue  *core.Queue
	editor *core.Editor

	mu       sync.Mutex
	conns    map[string]core.Client // browsing connections, one per site
	sessPass map[string]sessSecret  // passwords entered without "remember"
	previews map[string][]string    // sync request → deletions shown in its preview
}

func NewApp() *App {
	return &App{conns: map[string]core.Client{}, sessPass: map[string]sessSecret{}, previews: map[string][]string{}}
}

// sessSecret is a password typed for a site and the server it was typed
// for (core.ServerOf): if the site is changed to point elsewhere, e.g. with
// the CLI, it is not sent to the new server.
type sessSecret struct{ pass, server string }

// forgetSessionPassword drops a password typed without "remember": once a
// password is saved in the Keychain, an old session one must not win over it.
func (a *App) forgetSessionPassword(id string) {
	a.mu.Lock()
	delete(a.sessPass, id)
	a.mu.Unlock()
}

func (a *App) sessionPassword(id string) string {
	s, err := a.site(id)
	a.mu.Lock()
	defer a.mu.Unlock()
	sp, ok := a.sessPass[id]
	if !ok {
		return ""
	}
	if err != nil || core.ServerOf(s) != sp.server {
		delete(a.sessPass, id)
		return ""
	}
	return sp.pass
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	set := core.LoadSettings()
	a.queue = core.NewQueue(set.Workers)
	a.queue.Password = a.sessionPassword
	a.queue.OnChange = func(j core.Job) { runtime.EventsEmit(ctx, "job", jobView(j)) }
	core.OnHistoryError = func(err error) { runtime.EventsEmit(ctx, "historyError", err.Error()) }
	ed, err := core.NewEditor()
	if err == nil {
		ed.Password = a.sessionPassword
		ed.App = func() string { return core.LoadSettings().EditorApp }
		ed.OnChange = func(s core.EditSession) {
			s.Error = errorText(s.Error)
			runtime.EventsEmit(ctx, "edit", s)
		}
		a.editor = ed
	}
}

// shutdown closes the browsing connections, waiting a little for each to say
// goodbye to the server. Not with a.mu held and not forever: an FTP client
// stuck in an operation without a deadline keeps its own lock, and its Close
// would never return.
func (a *App) shutdown(ctx context.Context) {
	a.mu.Lock()
	conns := a.conns
	a.conns = map[string]core.Client{}
	a.mu.Unlock()
	closeAll(conns, closeWait)
}

var closeWait = 2 * time.Second

func closeAll(conns map[string]core.Client, wait time.Duration) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c core.Client) {
			defer wg.Done()
			c.Close()
		}(c)
	}
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wait):
	}
}

// ---------- sites ----------

type SiteView struct {
	core.Site
	Path        string `json:"path"`
	HasPassword bool   `json:"hasPassword"`
}

type StoreView struct {
	Folders []string   `json:"folders"`
	Sites   []SiteView `json:"sites"`
}

func (a *App) GetStore() (StoreView, error) {
	st, err := core.LoadStore()
	if err != nil {
		return StoreView{}, err
	}
	v := StoreView{Folders: st.Folders, Sites: []SiteView{}}
	if v.Folders == nil {
		v.Folders = []string{}
	}
	for _, s := range st.Sites {
		v.Sites = append(v.Sites, SiteView{Site: s, Path: s.FullPath()})
	}
	return v, nil
}

// GetSite returns one site and whether a password is stored for it.
func (a *App) GetSite(id string) (SiteView, error) {
	st, err := core.LoadStore()
	if err != nil {
		return SiteView{}, err
	}
	s, err := st.Find(id)
	if err != nil {
		return SiteView{}, err
	}
	return SiteView{Site: *s, Path: s.FullPath(), HasPassword: core.HasPassword(s.ID)}, nil
}

// SaveSite creates or updates a site from the edit dialog. An empty password
// keeps the stored one.
func (a *App) SaveSite(s core.Site, password string) (core.Site, error) {
	if s.Name == "" || s.Host == "" {
		return s, errors.New("nome e host sono obbligatori")
	}
	var saved core.Site
	err := core.Update(func(st *core.Store) error {
		if s.ID != "" {
			if cur, err := st.Find(s.ID); err == nil && cur.ID == s.ID {
				s = dialogFields(*cur, s)
			}
		}
		saved = *st.Upsert(s)
		return nil
	})
	if err != nil {
		return s, err
	}
	switch {
	case saved.Auth == core.AuthAsk:
		core.DeletePassword(saved.ID) // "ask every time": nothing stays saved
	case password != "":
		if err := core.SetPassword(saved.ID, password); err != nil {
			return saved, err
		}
		a.forgetSessionPassword(saved.ID)
	}
	a.dropConn(saved.ID)
	return saved, nil
}

// dialogFields puts what the edit dialog edits onto the site as stored now.
// The dialog sends the copy it loaded when it opened: the other fields
// (accepted certificate and host key, backupAsked, importedFrom…) may have
// changed since, e.g. by accepting a key on connect or with the CLI, and are
// kept. Upsert still clears the trust if the host or port changed.
func dialogFields(stored, d core.Site) core.Site {
	s := stored
	s.Name, s.Folder, s.Notes = d.Name, d.Folder, d.Notes
	s.Protocol, s.Host, s.Port, s.User, s.Auth, s.KeyFile = d.Protocol, d.Host, d.Port, d.User, d.Auth, d.KeyFile
	s.RemotePath, s.LocalPath = d.RemotePath, d.LocalPath
	s.ReadOnly, s.NoDelete, s.InsecureTLS, s.DisableEPSV, s.NoHistory = d.ReadOnly, d.NoDelete, d.InsecureTLS, d.DisableEPSV, d.NoHistory
	return s
}

func (a *App) DeleteSite(id string) error {
	a.dropConn(id)
	a.forgetSessionPassword(id)
	return core.Update(func(st *core.Store) error {
		st.Delete(id)
		return nil
	})
}

func (a *App) DuplicateSite(id string) (core.Site, error) {
	var saved core.Site
	err := core.Update(func(st *core.Store) error {
		s, err := st.Find(id)
		if err != nil {
			return err
		}
		c := *s
		c.ID, c.ImportedFrom = "", ""
		c.Name += " copia"
		saved = *st.Upsert(c)
		return nil
	})
	if err == nil {
		for _, suffix := range []string{"", ".passphrase"} { // password and SSH key passphrase
			if pw, err := core.GetPassword(id + suffix); err == nil {
				core.SetPassword(saved.ID+suffix, pw)
			}
		}
	}
	return saved, err
}

func (a *App) MoveSite(id, folder string) error {
	return core.Update(func(st *core.Store) error {
		s, err := st.Find(id)
		if err != nil {
			return err
		}
		s.Folder = folder
		return nil
	})
}

func (a *App) AddFolder(f string) error {
	f = core.CleanFolder(f)
	if f == "" {
		return errors.New("nome cartella vuoto")
	}
	return core.Update(func(st *core.Store) error {
		st.Folders = append(st.Folders, f)
		return nil
	})
}

func (a *App) RenameFolder(from, to string) error {
	return core.Update(func(st *core.Store) error {
		st.RenameFolder(from, to)
		return nil
	})
}

func (a *App) DeleteFolder(f string) error {
	return core.Update(func(st *core.Store) error { return st.DeleteFolder(f) })
}

// ---------- import ----------

func (a *App) Import(source string, pick bool) (core.ImportResult, error) {
	file := core.DefaultFileZillaPath()
	if source == "transmit" {
		file = core.DefaultTransmitPath()
	}
	if _, err := os.Stat(file); err != nil || pick {
		f, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{Title: "Scegli il file da importare"})
		if err != nil || f == "" {
			return core.ImportResult{}, errors.New("nessun file selezionato")
		}
		file = f
	}
	var items []core.Imported
	var skipped []string
	var err error
	prefix := "FileZilla"
	if source == "transmit" {
		prefix = "Transmit"
		items, skipped, err = core.ParseTransmit(file, prefix)
	} else {
		items, skipped, err = core.ParseFileZilla(file, prefix)
	}
	if err != nil {
		return core.ImportResult{}, err
	}
	return core.ApplyImport(source, items, skipped, nil)
}

// ---------- browsing ----------

// dropConn forgets the site's connections. They are closed in the background:
// an FTP client stuck in an operation keeps its lock and its Close waits for
// it, which must not hold a.mu (every listing, connection and queue password
// lookup needs it) nor the caller.
func (a *App) dropConn(id string) {
	a.mu.Lock()
	c := a.conns[id]
	delete(a.conns, id)
	a.mu.Unlock()
	if c != nil {
		go c.Close()
	}
	if a.editor != nil {
		a.editor.DropConn(id)
	}
}

// dropClient forgets c, which failed or went stale, if it is still the site's
// connection: another call may have replaced it with a new one meanwhile, and
// that one stays.
func (a *App) dropClient(id string, c core.Client) {
	a.mu.Lock()
	if a.conns[id] == c {
		delete(a.conns, id)
	}
	a.mu.Unlock()
	go c.Close()
}

func (a *App) site(id string) (*core.Site, error) {
	st, err := core.LoadStore()
	if err != nil {
		return nil, err
	}
	return st.Find(id)
}

func (a *App) client(id string) (*core.Site, core.Client, error) {
	s, err := a.site(id)
	if err != nil {
		return nil, nil, err
	}
	pw := a.sessionPassword(id)
	a.mu.Lock()
	c := a.conns[id]
	a.mu.Unlock()
	if c != nil {
		if core.Refresh(c, s) { // follows changes made with the CLI too
			return s, c, nil
		}
		a.dropClient(id, c)
	}
	c, err = core.Connect(s, pw)
	if err != nil {
		return s, nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if existing := a.conns[id]; existing != nil { // another call connected meanwhile
		if core.Refresh(existing, s) {
			go c.Close()
			return s, existing, nil
		}
		go existing.Close()
	}
	a.conns[id] = c
	return s, c, nil
}

// withClient runs fn, reconnecting once if the connection went stale.
func (a *App) withClient(id string, fn func(*core.Site, core.Client) error) error {
	s, c, err := a.client(id)
	if err != nil {
		return friendly(err)
	}
	if err = fn(s, c); err == nil || isPermanent(err) {
		return friendly(err)
	}
	a.dropClient(id, c) // only the one that failed: not one another call just made
	s, c, err2 := a.client(id)
	if err2 != nil {
		return friendly(err2)
	}
	return friendly(fn(s, c))
}

func isPermanent(err error) bool {
	if errors.Is(err, core.ErrReadOnly) || errors.Is(err, core.ErrNoDelete) || errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrIsDir) {
		return true
	}
	if strings.Contains(err.Error(), "CERT_UNTRUSTED") || strings.Contains(err.Error(), "HOSTKEY_UNTRUSTED") {
		return true
	}
	m := strings.ToLower(err.Error())
	for _, k := range []string{"no such file", "not found", "permission denied", "550", "553", "exists", "esiste già", "local_differs"} {
		if strings.Contains(m, k) {
			return true
		}
	}
	return false
}

func friendly(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, core.ErrNeedsSecret) {
		// a detail after the sentinel ("la chiave … è protetta da una
		// passphrase") is shown in the password dialog
		if d, ok := strings.CutPrefix(err.Error(), core.ErrNeedsSecret.Error()+": "); ok {
			return errors.New("NEED_PASSWORD: " + d)
		}
		return errors.New("NEED_PASSWORD")
	}
	m := err.Error()
	var te *textproto.Error // FTP reply: only the code counts, "530" may be in a file name
	if errors.As(err, &te) && te.Code == 530 || strings.Contains(m, "ssh: unable to authenticate") {
		return fmt.Errorf("NEED_PASSWORD: credenziali rifiutate (%s)", m)
	}
	return err
}

// errorText is friendly for the errors of queue jobs and edit sessions, which
// reach the app as text: a missing password reads NEED_PASSWORD like
// everywhere else in the UI, not as the CLI's "run `ftport sites
// set-password`".
func errorText(m string) string {
	need := core.ErrNeedsSecret.Error()
	if i := strings.Index(m, need); i >= 0 {
		if d, ok := strings.CutPrefix(m[i+len(need):], ": "); ok && d != "" {
			return "NEED_PASSWORD: " + d
		}
		return "NEED_PASSWORD"
	}
	if strings.Contains(m, "ssh: unable to authenticate") {
		return "NEED_PASSWORD: credenziali rifiutate (" + m + ")"
	}
	return m
}

func jobView(j core.Job) core.Job {
	j.Error = errorText(j.Error)
	return j
}

// Connect opens the site with a password typed by the user.
func (a *App) Connect(id, password string, remember bool) (string, error) {
	a.dropConn(id)
	if password != "" {
		s, err := a.site(id)
		if err != nil {
			return "", err
		}
		if remember && s.Auth != core.AuthAsk {
			if err := core.SetPassword(id, password); err != nil {
				return "", err
			}
			a.forgetSessionPassword(id)
		} else {
			a.mu.Lock()
			a.sessPass[id] = sessSecret{password, core.ServerOf(s)}
			a.mu.Unlock()
		}
	}
	var root string
	err := a.withClient(id, func(s *core.Site, c core.Client) error {
		root = core.ResolvePath(c, s, "")
		_, err := c.List(root)
		return err
	})
	return root, err
}

func (a *App) Disconnect(id string) { a.dropConn(id) }

// TrustCert remembers the certificate the user accepted for this site.
func (a *App) TrustCert(id, fingerprint string) error {
	a.dropConn(id)
	return core.Update(func(st *core.Store) error {
		s, err := st.Find(id)
		if err != nil {
			return err
		}
		s.TrustedCert = fingerprint
		return nil
	})
}

// TrustHostKey remembers the SSH host key ("type SHA256:…") the user
// accepted for this site.
func (a *App) TrustHostKey(id, key string) error {
	a.dropConn(id)
	return core.Update(func(st *core.Store) error {
		s, err := st.Find(id)
		if err != nil {
			return err
		}
		s.TrustedHostKey = key
		return nil
	})
}

func (a *App) List(id, dir string) ([]core.Entry, error) {
	var out []core.Entry
	err := a.withClient(id, func(s *core.Site, c core.Client) error {
		var err error
		out, err = c.List(dir)
		return err
	})
	if out == nil {
		out = []core.Entry{}
	}
	return out, err
}

func (a *App) Mkdir(id, p string) error {
	return a.withClient(id, func(s *core.Site, c core.Client) error { return c.Mkdir(p) })
}

// NewFile creates an empty file; it never truncates an existing one.
func (a *App) NewFile(id, p string) error {
	return a.withClient(id, func(s *core.Site, c core.Client) error {
		if err := mustNotExist(c, p); err != nil {
			return err
		}
		return c.Store(p, strings.NewReader(""))
	})
}

// Rename refuses to replace an existing file or folder.
func (a *App) Rename(id, from, to string) error {
	return a.withClient(id, func(s *core.Site, c core.Client) error {
		if path.Clean(from) == path.Clean(to) {
			return nil
		}
		taken, err := core.RenameTaken(c, from, to)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("esiste già un elemento chiamato “%s”", path.Base(to))
		}
		if err := c.Rename(from, to); err != nil {
			return err
		}
		core.RecordRename(c, from, to)
		return nil
	})
}

func mustNotExist(c core.Client, p string) error {
	ok, err := core.Exists(c, p)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("esiste già un elemento chiamato “%s”", path.Base(p))
	}
	return nil
}

func (a *App) Delete(id string, paths []string) error {
	return a.withClient(id, func(s *core.Site, c core.Client) error {
		for _, p := range paths {
			// cleaned first: "/." or "//" is the root too
			if p == "" || path.Clean(p) == "/" || path.Clean(p) == "." {
				return errors.New("non posso eliminare la radice")
			}
			if err := core.RemoveAll(c, path.Clean(p)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *App) Chmod(id, p, mode string) error {
	var m uint32
	if _, err := fmt.Sscanf(mode, "%o", &m); err != nil {
		return errors.New("permessi non validi (es. 644)")
	}
	return a.withClient(id, func(s *core.Site, c core.Client) error { return c.Chmod(p, m) })
}

// ---------- transfers ----------

// Download queues remote paths for download into localDir
// (the default download folder when empty).
func (a *App) Download(id string, remotes []string, localDir string, policy string) error {
	s, err := a.site(id)
	if err != nil {
		return err
	}
	if localDir == "" {
		localDir = core.LoadSettings().DownloadDir
	}
	localDir = core.ExpandHome(localDir)
	for _, r := range remotes {
		a.queue.Add(s, "download", localDir, r, core.Policy(policy))
	}
	return nil
}

func (a *App) DownloadConflicts(remotes []string, localDir string) []string {
	if localDir == "" {
		localDir = core.LoadSettings().DownloadDir
	}
	return core.DownloadConflicts(remotes, core.ExpandHome(localDir))
}

func (a *App) Upload(id string, locals []string, remoteDir string, policy string) error {
	s, err := a.site(id)
	if err != nil {
		return err
	}
	for _, l := range locals {
		a.queue.Add(s, "upload", l, path.Clean(remoteDir), core.Policy(policy))
	}
	return nil
}

func (a *App) UploadConflicts(id string, locals []string, remoteDir string) ([]string, error) {
	var out []string
	err := a.withClient(id, func(s *core.Site, c core.Client) error {
		var err error
		out, err = core.UploadConflicts(c, locals, remoteDir)
		return err
	})
	return out, err
}

// PickUpload opens a chooser for files (or one folder) to upload.
func (a *App) PickUpload(folders bool) []string {
	if folders {
		d, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{Title: "Carica cartella"})
		if err != nil || d == "" {
			return []string{}
		}
		return []string{d}
	}
	picks, err := runtime.OpenMultipleFilesDialog(a.ctx, runtime.OpenDialogOptions{Title: "Carica file"})
	if err != nil || picks == nil {
		return []string{}
	}
	return picks
}

// ---------- sync ----------

type SyncRequest struct {
	SiteID    string   `json:"siteId"`
	Local     string   `json:"local"`
	Remote    string   `json:"remote"`
	Direction string   `json:"direction"` // up | down
	Delete    bool     `json:"delete"`
	Exclude   []string `json:"exclude"`
}

func (a *App) checkSync(r SyncRequest) error {
	if r.Local == "" || r.Remote == "" {
		return errors.New("indica la cartella locale e quella remota")
	}
	if !filepath.IsAbs(r.Local) {
		return errors.New("indica il percorso completo della cartella locale (es. /Users/…/progetto)")
	}
	if r.Direction != "up" && r.Direction != "down" {
		return errors.New("direzione non valida")
	}
	s, err := a.site(r.SiteID)
	if err != nil {
		return err
	}
	if r.Direction == "up" && s.ReadOnly {
		return core.ErrReadOnly
	}
	if r.Direction == "up" && r.Delete && s.NoDelete {
		return errors.New("questo sito vieta le eliminazioni: togli \"elimina i file in più\"")
	}
	return nil
}

func (r SyncRequest) key() string {
	b, _ := json.Marshal(r)
	return string(b)
}

func (a *App) SyncPlan(r SyncRequest) (core.SyncSummary, error) {
	r.Local = core.ExpandHome(r.Local) // before key(): preview and start must match
	if err := a.checkSync(r); err != nil {
		return core.SyncSummary{}, err
	}
	var items []core.Item
	err := a.withClient(r.SiteID, func(s *core.Site, c core.Client) error {
		var err error
		items, err = core.PlanSync(c, r.Local, r.Remote, r.Direction, r.Delete, r.Exclude)
		return err
	})
	if err == nil {
		a.mu.Lock()
		a.previews[r.key()] = core.DeleteKeys(items)
		a.mu.Unlock()
	}
	return core.Summarize(items), err
}

// SyncStart queues a sync the user previewed with SyncPlan. With deletions it
// deletes only what the preview showed.
func (a *App) SyncStart(r SyncRequest) error {
	r.Local = core.ExpandHome(r.Local)
	if err := a.checkSync(r); err != nil {
		return err
	}
	s, err := a.site(r.SiteID)
	if err != nil {
		return err
	}
	a.mu.Lock()
	approved, previewed := a.previews[r.key()]
	a.mu.Unlock()
	if r.Delete && !previewed {
		return errors.New("guarda prima l'anteprima: con le eliminazioni la sincronizzazione parte solo dopo")
	}
	// The local folder mirrors the site's remote path (copies of edited files
	// go there too): remember the chosen folder only if the site has none and
	// this sync is of that very remote path.
	if s.LocalPath == "" && s.RemotePath != "" && path.Clean(r.Remote) == path.Clean("/"+s.RemotePath) {
		core.Update(func(st *core.Store) error {
			if x, err := st.Find(s.ID); err == nil && x.LocalPath == "" {
				x.LocalPath = r.Local
			}
			return nil
		})
	}
	a.queue.AddJob(&core.Job{SiteID: s.ID, SiteName: s.FullPath(), Direction: "sync-" + r.Direction,
		Local: r.Local, Remote: r.Remote, Delete: r.Delete, Exclude: r.Exclude, Policy: core.PolicyChanged, Approved: approved})
	return nil
}

func (a *App) DefaultExcludes() []string { return core.DefaultSyncExcludes }

func (a *App) Jobs() []core.Job {
	jobs := a.queue.Jobs()
	for i := range jobs {
		jobs[i] = jobView(jobs[i])
	}
	return jobs
}

func (a *App) CancelJob(id string) { a.queue.Cancel(id) }
func (a *App) RetryJob(id string)  { a.queue.Retry(id) }
func (a *App) ClearFinishedJobs()  { a.queue.ClearFinished() }

// RevealLocal shows a local file in the Finder.
func (a *App) RevealLocal(p string) error {
	if _, err := os.Stat(p); err != nil {
		return fmt.Errorf("non trovo %s: è stato spostato o eliminato?", p)
	}
	return exec.Command("open", "-R", p).Run()
}

// ---------- remote editing ----------

// Edit opens a remote file in the editor. mode is "" (fail with LOCAL_DIFFERS
// if the local copy has changes of its own), "server" or "local".
func (a *App) Edit(id, remote, mode string) (core.EditSession, error) {
	if a.editor == nil {
		return core.EditSession{}, errors.New("editor non disponibile")
	}
	s, err := a.editor.Open(id, remote, mode)
	return s, friendly(err)
}

func (a *App) EditSessions() []core.EditSession {
	if a.editor == nil {
		return []core.EditSession{}
	}
	return a.editor.Sessions()
}

// CloseEdit stops an edit session. It returns the path of the local copy
// when it was kept because it holds changes the server does not have.
func (a *App) CloseEdit(id string) string {
	if a.editor == nil {
		return ""
	}
	return a.editor.Close(id)
}

// ---------- history ----------

// HistoryVersions lists the recorded versions of a remote file, newest first.
func (a *App) HistoryVersions(id, remote string) ([]core.Version, error) {
	return core.HistoryVersions(id, remote, 500)
}

// HistoryLog lists the latest recorded operations of a site, optionally only
// those under a remote folder.
func (a *App) HistoryLog(id, under string) ([]core.HistoryCommit, error) {
	return core.HistoryLog(id, under, 300)
}

// HistoryDiff compares a version of a file with the one before it.
func (a *App) HistoryDiff(id, remote, rev string) (*core.HistoryDiffResult, error) {
	return core.HistoryDiff(id, remote, rev)
}

// HistoryOpen opens a read-only copy of a version in the editor.
func (a *App) HistoryOpen(id, remote, rev string) error {
	p, err := core.HistorySnapshot(id, remote, rev)
	if err != nil {
		return err
	}
	return core.OpenFile(core.LoadSettings().EditorApp, p)
}

// HistoryRestore uploads a version of a file back to the server.
func (a *App) HistoryRestore(id, remote, rev string) error {
	return a.withClient(id, func(s *core.Site, c core.Client) error {
		return core.HistoryRestore(c, s, remote, rev)
	})
}

// HistoryReveal shows the site's history repository in the Finder.
func (a *App) HistoryReveal(id string) error {
	dir, err := core.HistoryDir(id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); err != nil {
		return errors.New("nessuna versione registrata per questo sito")
	}
	return exec.Command("open", "-R", dir).Run()
}

// ---------- settings ----------

func (a *App) GetSettings() core.Settings { return core.LoadSettings() }

func (a *App) SaveSettings(s core.Settings) error {
	s.DownloadDir = core.ExpandHome(strings.TrimSpace(s.DownloadDir))
	ex := []string{}
	for _, p := range s.HistoryExclude {
		if p = strings.TrimSpace(p); p != "" {
			ex = append(ex, p)
		}
	}
	s.HistoryExclude = ex
	if s.HistoryMaxMB < 0 {
		s.HistoryMaxMB = 0
	}
	if err := core.SaveSettings(s); err != nil {
		return err
	}
	a.queue.SetWorkers(s.Workers)
	return nil
}

func (a *App) PickApp() string {
	f, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{Title: "Scegli l'editor", DefaultDirectory: "/Applications"})
	if err != nil || f == "" {
		return ""
	}
	return f
}

// DefaultBackupDir suggests ~/FTPort-backup/<folder>/<site> as the site's local folder.
func (a *App) DefaultBackupDir(id string) string {
	s, err := a.site(id)
	if err != nil {
		return ""
	}
	parts := []string{os.Getenv("HOME"), "FTPort-backup"}
	for _, p := range strings.Split(s.FullPath(), "/") {
		if p = strings.TrimSpace(strings.ReplaceAll(p, ":", "-")); p != "" && p != "." && p != ".." {
			parts = append(parts, p)
		}
	}
	return filepath.Join(parts...)
}

// SetBackupFolder records that the first-connect prompt was answered and,
// if dir is not empty, sets it as the site's local folder.
func (a *App) SetBackupFolder(id, dir string) error {
	return core.Update(func(st *core.Store) error {
		x, err := st.Find(id)
		if err != nil {
			return err
		}
		x.BackupAsked = true
		if dir = core.ExpandHome(strings.TrimSpace(dir)); dir != "" {
			x.LocalPath = dir
		}
		return nil
	})
}

func (a *App) PickDir() string {
	d, _ := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{CanCreateDirectories: true})
	return d
}

// PickDirFrom opens the folder picker at start, or at its nearest existing parent.
func (a *App) PickDirFrom(start string) string {
	for start != "" && start != "/" {
		if fi, err := os.Stat(start); err == nil && fi.IsDir() {
			break
		}
		start = filepath.Dir(start)
	}
	d, _ := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{Title: "Cartella locale", DefaultDirectory: start, CanCreateDirectories: true})
	return d
}

func (a *App) PickKeyFile() string {
	f, _ := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{Title: "Chiave privata", DefaultDirectory: os.Getenv("HOME") + "/.ssh", ShowHiddenFiles: true})
	return f
}
