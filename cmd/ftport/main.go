// Command ftport is the scriptable side of FTPort: every command prints JSON
// ({"ok":true,...} or {"ok":false,"error":"..."}) so tools and agents such as
// Claude can drive it. Passwords live in the macOS Keychain and are never
// printed.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"ftport/core"
)

const usage = `ftport — FTP/FTPS/SFTP client (JSON output)

Sites (a <site> is its id, "Folder/Name", or a unique name):
  ftport sites list [--folder F]
  ftport sites show <site> [--with-notes]
  ftport sites add --name N --host H [--protocol ftp|ftps|ftps-implicit|sftp] [--port P]
                  [--user U] [--folder F] [--remote-path /x] [--local-path ~/x]
                  [--auth password|key|agent|anonymous|ask] [--key-file ~/.ssh/id] [--password-stdin]
  ftport sites set <site> key=value...   (name folder host port user protocol auth keyFile
                                          remotePath localPath notes readOnly noDelete
                                          insecureTLS disableEPSV history)
  ftport sites set-password <site>       (reads the password from stdin)
  ftport sites rm <site>
  ftport folders list | add <F> | mv <F> <G> | rm <F>
  ftport import filezilla [--file PATH] [--folder PREFIX] [--dry-run]
  ftport import transmit  [--file PATH] [--folder PREFIX] [--dry-run]

Files (relative paths are resolved against the site's remote path or home):
  ftport test  <site>
  ftport ls    <site> [path] [--recursive] [--depth N]
  ftport stat  <site> <path>
  ftport cat   <site> <path>             (raw bytes to stdout)
  ftport write <site> <path>             (raw bytes from stdin)
  ftport get   <site> <remote> [local]   (files or folders)
  ftport put   <site> <local> [remote]   (files or folders)
        get/put options: --if-changed (only missing or different files)
                         --skip-existing (never overwrite)
  ftport sync  <site> <local-dir> <remote-dir> --up|--down [--delete [--yes]] [--dry-run]
              [--exclude "pat1,pat2"]   (default excludes: .git node_modules .DS_Store …)
              --up makes the server like the local folder, --down the opposite.
              Always run with --dry-run first and show the plan to the user.
              --delete needs --yes to run for real; local files go to the Trash.
  ftport mkdir <site> <path>
  ftport mv    <site> <from> <to> [--force]   (fails if <to> exists, unless --force)
  ftport rm    <site> <path> [--recursive]   (a symlink is removed, never followed)
  ftport chmod <site> <mode> <path>      (e.g. 644; FTP needs SITE CHMOD on the server)

History (every file downloaded, uploaded, synced, edited, written, deleted or
renamed is recorded in a git repository per site; a <rev> is a commit hash,
also abbreviated, or HEAD, HEAD~1…):
  ftport history log      <site> [path] [--limit N]   (latest operations, optionally under a folder)
  ftport history versions <site> <path> [--limit N]   (versions of one file, newest first)
  ftport history show     <site> <path> [--rev R]     (raw bytes of a version to stdout; default latest)
  ftport history diff     <site> <path> [--rev R]     (a version against the one before it)
  ftport history restore  <site> <path> --rev R       (uploads that version to the server)

Unknown options are an error.
`

type args struct {
	pos   []string
	flags map[string]string
}

var boolFlags = map[string]bool{"with-notes": true, "dry-run": true, "if-changed": true, "skip-existing": true, "up": true, "down": true, "delete": true, "yes": true, "no-atomic": true, "recursive": true, "r": true, "password-stdin": true, "help": true, "h": true, "force": true}

// valueFlags take a value: "--exclude --dry-run" must not swallow --dry-run
// as the pattern and then run for real.
var valueFlags = map[string]bool{"folder": true, "file": true, "depth": true, "exclude": true, "name": true, "host": true, "protocol": true, "port": true, "user": true, "remote-path": true, "local-path": true, "auth": true, "key-file": true, "limit": true, "rev": true}

func parse(in []string) args {
	a := args{flags: map[string]string{}}
	for i := 0; i < len(in); i++ {
		s := in[i]
		if s == "--" {
			a.pos = append(a.pos, in[i+1:]...)
			break
		}
		if strings.HasPrefix(s, "-") && len(s) > 1 {
			k := strings.TrimLeft(s, "-")
			if eq := strings.IndexByte(k, '='); eq >= 0 {
				name, v := k[:eq], k[eq+1:]
				if boolFlags[name] {
					// --yes=false must not count as --yes
					switch strings.ToLower(v) {
					case "true", "1", "yes":
						v = "true"
					case "false", "0", "no":
						continue
					default:
						fail(fmt.Errorf("--%s takes no value (or true/false), got %q", name, v))
					}
				}
				a.flags[name] = v
			} else if valueFlags[k] && (i+1 >= len(in) || strings.HasPrefix(in[i+1], "-") && len(in[i+1]) > 1) {
				fail(fmt.Errorf("--%s needs a value (use --%s=VALUE for a value starting with -)", k, k))
			} else if boolFlags[k] || i+1 >= len(in) {
				a.flags[k] = "true"
			} else {
				a.flags[k] = in[i+1]
				i++
			}
			continue
		}
		a.pos = append(a.pos, s)
	}
	return a
}

// unknownFlags lists the options in a that the command does not take.
func unknownFlags(a args, allowed ...string) []string {
	ok := map[string]bool{"help": true, "h": true}
	for _, k := range allowed {
		ok[k] = true
	}
	var bad []string
	for k := range a.flags {
		if !ok[k] {
			bad = append(bad, k)
		}
	}
	sort.Strings(bad)
	return bad
}

// only stops on an option the command does not take: a typo such as
// --dryrun must not run the real thing.
func only(a args, allowed ...string) {
	if bad := unknownFlags(a, allowed...); len(bad) > 0 {
		fail(fmt.Errorf("unknown option --%s (run `ftport help`)", bad[0]))
	}
}

func (a args) has(k ...string) bool {
	for _, x := range k {
		if _, ok := a.flags[x]; ok {
			return true
		}
	}
	return false
}

func out(v map[string]interface{}) {
	v["ok"] = true
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func fail(err error) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.Encode(map[string]interface{}{"ok": false, "error": err.Error()})
	os.Exit(1)
}

func need(a args, n int, what string) {
	if len(a.pos) < n {
		fail(fmt.Errorf("usage: ftport %s", what))
	}
}

type siteView struct {
	core.Site
	Path        string `json:"path"`
	HasPassword bool   `json:"hasPassword"`
}

func view(s core.Site, withSecretCheck bool) siteView {
	v := siteView{Site: s, Path: s.FullPath()}
	if withSecretCheck {
		v.HasPassword = core.HasPassword(s.ID)
	}
	return v
}

func findSite(ref string) *core.Site {
	st, err := core.LoadStore()
	if err != nil {
		fail(err)
	}
	s, err := st.Find(ref)
	if err != nil {
		fail(err)
	}
	return s
}

func connect(ref string) (*core.Site, core.Client) {
	s := findSite(ref)
	c, err := core.Connect(s, os.Getenv("FTPORT_PASSWORD"))
	var ce *core.CertError
	if errors.As(err, &ce) {
		fail(fmt.Errorf("connecting to %s: %s (%s; fingerprint %s)", s.FullPath(), core.CertHint, ce.Info.Reason, ce.Info.Fingerprint))
	}
	var he *core.HostKeyError
	if errors.As(err, &he) {
		fail(fmt.Errorf("connecting to %s: %s (%s; %s %s)", s.FullPath(), core.HostKeyHint, he.Info.Reason, he.Info.KeyType, he.Info.Fingerprint))
	}
	if err != nil {
		fail(fmt.Errorf("connecting to %s: %w", s.FullPath(), err))
	}
	return s, c
}

func opts(a args) core.Opts {
	o := core.Opts{Policy: core.PolicyOverwrite, Atomic: core.LoadSettings().AtomicUploads && !a.has("no-atomic")}
	if a.has("if-changed") {
		o.Policy = core.PolicyChanged
	}
	if a.has("skip-existing") {
		o.Policy = core.PolicySkip
	}
	return o
}

func readSecret() string {
	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadString('\n')
	if err != nil && err != io.EOF {
		fail(err)
	}
	return strings.TrimRight(line, "\r\n")
}

// holdsRoot reports whether deleting p would delete the site root: p is the
// root, "/" or a folder that contains it (reached with "..").
func holdsRoot(p, root string) bool {
	p = strings.TrimSuffix(p, "/")
	return p == "" || strings.HasPrefix(strings.TrimSuffix(root, "/")+"/", p+"/")
}

// absRemote makes p absolute for comparisons: with a relative remotePath
// ("public_html") ".." resolves to "." (the home folder), which holds the
// root but does not look like a parent of it. An absolute p stays as it is.
func absRemote(home, p string) string {
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return path.Join("/", home, p)
}

// parseBool reads an on/off value; anything else is an error, so a typo
// never turns a protection off.
func parseBool(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "y", "on", "si", "sì", "s":
		return true, nil
	case "0", "false", "no", "n", "off":
		return false, nil
	}
	return false, fmt.Errorf("invalid on/off value %q (use true or false)", v)
}

func setField(s *core.Site, k, v string) error {
	var berr error
	b := func() bool {
		x, err := parseBool(v)
		berr = err
		return x
	}
	if err := setField1(s, k, v, b); err != nil {
		return err
	}
	return berr
}

func setField1(s *core.Site, k, v string, b func() bool) error {
	switch strings.ToLower(k) {
	case "name":
		s.Name = v
	case "folder":
		s.Folder = v
	case "host":
		s.Host = v
	case "port":
		p, err := strconv.Atoi(v)
		if err != nil {
			return err
		}
		s.Port = p
	case "user":
		s.User = v
	case "protocol":
		s.Protocol = core.Protocol(v)
	case "auth":
		switch a := core.AuthType(v); a {
		case core.AuthPassword, core.AuthKey, core.AuthAgent, core.AuthAnonymous, core.AuthAsk:
			s.Auth = a
		default:
			return fmt.Errorf("invalid auth %q (password, key, agent, anonymous, ask)", v)
		}
	case "keyfile":
		s.KeyFile = v
	case "remotepath":
		s.RemotePath = v
	case "localpath":
		s.LocalPath = core.ExpandHome(v)
	case "notes":
		s.Notes = v
	case "readonly":
		s.ReadOnly = b()
	case "nodelete":
		s.NoDelete = b()
	case "insecuretls":
		s.InsecureTLS = b()
	case "disableepsv":
		s.DisableEPSV = b()
	case "history":
		s.NoHistory = !b()
	default:
		return fmt.Errorf("unknown field %q", k)
	}
	return nil
}

// cliMayChange refuses edits that weaken a site's protection. The CLI is
// driven by agents and these settings are there to keep them in check, so
// loosening them is left to the FTPort app.
func cliMayChange(before, after core.Site, hasPassword bool) error {
	app := "can only be changed in the FTPort app"
	switch {
	case before.ReadOnly && !after.ReadOnly:
		return fmt.Errorf("readOnly %s", app)
	case before.NoDelete && !after.NoDelete:
		return fmt.Errorf("noDelete %s", app)
	case !before.InsecureTLS && after.InsecureTLS:
		return fmt.Errorf("insecureTLS %s", app)
	case hasPassword && !strings.EqualFold(before.Host, after.Host):
		return fmt.Errorf("host %s while a password is saved (it would be sent to the new host)", app)
	case before.Protocol != core.ProtoFTP && after.Protocol == core.ProtoFTP:
		return errors.New("switching to plain FTP (unencrypted) can only be done in the FTPort app")
	case !before.NoHistory && after.NoHistory:
		return fmt.Errorf("turning the history off %s", app)
	}
	return nil
}

// validAuth refuses SSH key or agent authentication on FTP/FTPS: the secret
// saved for such a site is a key's passphrase, which FTP would send as the
// password.
func validAuth(s core.Site) error {
	if s.Protocol != core.ProtoSFTP && (s.Auth == core.AuthKey || s.Auth == core.AuthAgent) {
		return fmt.Errorf("auth=%s works only with protocol sftp", s.Auth)
	}
	return nil
}

func validProto(p core.Protocol) bool {
	switch p {
	case core.ProtoFTP, core.ProtoFTPS, core.ProtoFTPSImplicit, core.ProtoSFTP:
		return true
	}
	return false
}

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		return
	}
	cmd := os.Args[1]
	a := parse(os.Args[2:])
	if a.has("help", "h") || cmd == "help" || cmd == "--help" || cmd == "-h" {
		fmt.Print(usage)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	core.OnHistoryError = func(err error) { fmt.Fprintln(os.Stderr, "warning:", err) }

	switch cmd {
	case "history":
		history(a)
	case "sites":
		sites(a)
	case "folders":
		folders(a)
	case "import":
		only(a, "file", "folder", "dry-run")
		need(a, 1, "import filezilla|transmit")
		var items []core.Imported
		var skipped []string
		var err error
		prefix := a.flags["folder"]
		switch a.pos[0] {
		case "filezilla":
			f := a.flags["file"]
			if f == "" {
				f = core.DefaultFileZillaPath()
			}
			items, skipped, err = core.ParseFileZilla(f, prefix)
		case "transmit":
			f := a.flags["file"]
			if f == "" {
				f = core.DefaultTransmitPath()
			}
			items, skipped, err = core.ParseTransmit(f, prefix)
		default:
			fail(fmt.Errorf("unknown source %q", a.pos[0]))
		}
		if err != nil {
			fail(err)
		}
		if a.has("dry-run") {
			folders := map[string]int{}
			withPw := 0
			for _, it := range items {
				folders[it.Site.Folder]++
				if it.Password != "" {
					withPw++
				}
			}
			out(map[string]interface{}{"dryRun": true, "sites": len(items), "withPassword": withPw, "folders": folders, "skipped": skipped})
			return
		}
		// re-importing must not loosen a site more than `sites set` may
		res, err := core.ApplyImport(a.pos[0], items, skipped, func(old, updated core.Site) error {
			return cliMayChange(old, updated, core.HasPassword(old.ID))
		})
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"result": res})
	case "test":
		only(a)
		need(a, 1, "test <site>")
		s, c := connect(a.pos[0])
		defer c.Close()
		root := core.ResolvePath(c, s, "")
		_, err := c.List(root)
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"site": s.FullPath(), "home": c.Home(), "root": root})
	case "ls":
		only(a, "recursive", "r", "depth")
		need(a, 1, "ls <site> [path]")
		s, c := connect(a.pos[0])
		defer c.Close()
		p := ""
		if len(a.pos) > 1 {
			p = a.pos[1]
		}
		dir := core.ResolvePath(c, s, p)
		depth := 1
		if a.has("recursive", "r") {
			depth = 50
		}
		if d, err := strconv.Atoi(a.flags["depth"]); err == nil {
			depth = d
		}
		var all []core.Entry
		var walk func(d string, lvl int) error
		walk = func(d string, lvl int) error {
			items, err := c.List(d)
			if err != nil {
				return err
			}
			all = append(all, items...)
			if lvl < depth {
				for _, it := range items {
					if it.IsDir && !it.IsLink {
						if err := walk(it.Path, lvl+1); err != nil {
							return err
						}
					}
				}
			}
			return nil
		}
		if err := walk(dir, 1); err != nil {
			fail(err)
		}
		if all == nil {
			all = []core.Entry{}
		}
		out(map[string]interface{}{"path": dir, "entries": all})
	case "stat":
		only(a)
		need(a, 2, "stat <site> <path>")
		s, c := connect(a.pos[0])
		defer c.Close()
		e, err := c.Stat(core.ResolvePath(c, s, a.pos[1]))
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"entry": e})
	case "cat":
		only(a)
		need(a, 2, "cat <site> <path>")
		s, c := connect(a.pos[0])
		defer c.Close()
		if err := c.Retrieve(core.ResolvePath(c, s, a.pos[1]), os.Stdout); err != nil {
			fail(err)
		}
	case "write":
		only(a, "no-atomic")
		need(a, 2, "write <site> <path>")
		s, c := connect(a.pos[0])
		defer c.Close()
		p := core.ResolvePath(c, s, a.pos[1])
		existing, err := core.Existing(c, p)
		if err != nil {
			fail(err)
		}
		hist := core.NewHistoryBatch(s, core.HistWrite, "")
		var in io.Reader = os.Stdin
		cp := hist.Capture(p, 0)
		if cp != nil {
			in = io.TeeReader(os.Stdin, cp)
		}
		if err := core.StoreFile(c, p, in, opts(a).Atomic, existing); err != nil {
			fail(err)
		}
		hist.PutCaptured(p, cp)
		hist.Commit()
		out(map[string]interface{}{"path": p})
	case "get":
		only(a, "if-changed", "skip-existing", "no-atomic")
		need(a, 2, "get <site> <remote> [local]")
		s, c := connect(a.pos[0])
		defer c.Close()
		remote := core.ResolvePath(c, s, a.pos[1])
		local := "."
		if len(a.pos) > 2 {
			local = a.pos[2]
		}
		local, _ = filepath.Abs(core.ExpandHome(local))
		var bytes int64
		var files int
		err := core.Download(ctx, c, remote, local, opts(a), func(d, t int64, df, tf int, cur string) { bytes, files = d, df })
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"remote": remote, "local": local, "bytes": bytes, "files": files})
	case "put":
		only(a, "if-changed", "skip-existing", "no-atomic")
		need(a, 2, "put <site> <local> [remote]")
		s, c := connect(a.pos[0])
		defer c.Close()
		local, _ := filepath.Abs(core.ExpandHome(a.pos[1]))
		r := ""
		if len(a.pos) > 2 {
			r = a.pos[2]
		}
		remote := core.ResolvePath(c, s, r)
		var bytes int64
		var files int
		err := core.Upload(ctx, c, local, remote, opts(a), func(d, t int64, df, tf int, cur string) { bytes, files = d, df })
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"local": local, "remote": remote, "bytes": bytes, "files": files})
	case "sync":
		only(a, "up", "down", "delete", "yes", "dry-run", "exclude", "no-atomic")
		need(a, 3, "sync <site> <local-dir> <remote-dir> --up|--down [--delete [--yes]] [--dry-run]")
		dir := ""
		if a.has("up") {
			dir = "up"
		}
		if a.has("down") {
			dir = "down"
		}
		if dir == "" || a.has("up") && a.has("down") {
			fail(fmt.Errorf("pass --up (local → server) or --down (server → local)"))
		}
		if a.has("delete") && !a.has("dry-run") && !a.has("yes") {
			fail(fmt.Errorf("--delete removes files: run with --dry-run first, show the plan to the user, then repeat with --yes"))
		}
		if dir == "up" && a.has("delete") {
			if st := findSite(a.pos[0]); st.NoDelete || st.ReadOnly {
				fail(fmt.Errorf("--delete is not allowed: the site forbids deletions"))
			}
		}
		s, c := connect(a.pos[0])
		defer c.Close()
		local, _ := filepath.Abs(core.ExpandHome(a.pos[1])) // a quoted "~/x" too
		remote := core.ResolvePath(c, s, a.pos[2])
		var ex []string
		if v := a.flags["exclude"]; v != "" {
			for _, p := range strings.Split(v, ",") {
				if p = strings.TrimSpace(p); p != "" {
					ex = append(ex, p)
				}
			}
		}
		items, err := core.PlanSync(c, local, remote, dir, a.has("delete"), ex)
		if err != nil {
			fail(err)
		}
		sum := core.Summarize(items)
		if a.has("dry-run") {
			out(map[string]interface{}{"dryRun": true, "local": local, "remote": remote, "direction": dir, "plan": sum})
			return
		}
		o := opts(a)
		o.History = core.HistSyncUp
		if dir == "down" {
			o.History = core.HistSyncDown
		}
		if err := core.Run(ctx, c, items, o, nil); err != nil {
			fail(err)
		}
		sum.Items = nil
		out(map[string]interface{}{"local": local, "remote": remote, "direction": dir, "done": sum})
	case "mkdir":
		only(a)
		need(a, 2, "mkdir <site> <path>")
		s, c := connect(a.pos[0])
		defer c.Close()
		p := core.ResolvePath(c, s, a.pos[1])
		if err := core.MkdirAll(c, p); err != nil {
			fail(err)
		}
		out(map[string]interface{}{"path": p})
	case "mv":
		only(a, "force")
		need(a, 3, "mv <site> <from> <to> [--force]")
		s, c := connect(a.pos[0])
		defer c.Close()
		from, to := core.ResolvePath(c, s, a.pos[1]), core.ResolvePath(c, s, a.pos[2])
		if e, err := c.Stat(to); err == nil && e.IsDir {
			// "mv Foo foo" on a server that ignores case finds Foo itself:
			// that is a rename, not a move into it
			taken, err := core.RenameTaken(c, from, to)
			if err != nil {
				fail(err)
			}
			if taken {
				to = path.Join(to, path.Base(from))
			}
		}
		if from == to {
			fail(fmt.Errorf("%s: source and destination are the same", from))
		}
		if !a.has("force") {
			taken, err := core.RenameTaken(c, from, to)
			if err != nil {
				fail(err)
			}
			if taken {
				fail(fmt.Errorf("%s already exists: pass --force to replace it", to))
			}
		}
		if err := c.Rename(from, to); err != nil {
			fail(err)
		}
		core.RecordRename(c, from, to)
		out(map[string]interface{}{"from": from, "to": to})
	case "rm":
		only(a, "recursive", "r")
		need(a, 2, "rm <site> <path> [--recursive]")
		s, c := connect(a.pos[0])
		defer c.Close()
		p := core.ResolvePath(c, s, a.pos[1])
		if root := core.ResolvePath(c, s, ""); holdsRoot(absRemote(c.Home(), p), absRemote(c.Home(), root)) {
			fail(fmt.Errorf("refusing to delete %s: it is the site root or contains it (%s)", p, root))
		}
		e, err := core.Lstat(c, p)
		if err != nil {
			fail(err)
		}
		if e.IsDir && !e.IsLink && !a.has("recursive", "r") {
			fail(fmt.Errorf("%s is a directory: pass --recursive", p))
		}
		if err := core.RemoveAll(c, p); err != nil {
			fail(err)
		}
		out(map[string]interface{}{"removed": p})
	case "chmod":
		only(a)
		need(a, 3, "chmod <site> <mode> <path>")
		s, c := connect(a.pos[0])
		defer c.Close()
		m, err := strconv.ParseUint(a.pos[1], 8, 32)
		if err != nil {
			fail(fmt.Errorf("mode must be octal, e.g. 644"))
		}
		p := core.ResolvePath(c, s, a.pos[2])
		if err := c.Chmod(p, uint32(m)); err != nil {
			fail(err)
		}
		out(map[string]interface{}{"path": p, "mode": a.pos[1]})
	default:
		fail(fmt.Errorf("unknown command %q (run `ftport help`)", cmd))
	}
}

func sites(a args) {
	need(a, 1, "sites list|show|add|set|set-password|rm")
	switch a.pos[0] {
	case "list", "ls":
		only(a, "folder")
		st, err := core.LoadStore()
		if err != nil {
			fail(err)
		}
		f := core.CleanFolder(a.flags["folder"])
		list := []siteView{}
		for _, s := range st.Sites {
			if f != "" && s.Folder != f && !strings.HasPrefix(s.Folder, f+"/") {
				continue
			}
			v := view(s, false)
			v.Notes = "" // notes can be long / sensitive; use `sites show`
			list = append(list, v)
		}
		out(map[string]interface{}{"folders": st.Folders, "sites": list})
	case "show":
		only(a, "with-notes")
		need(a, 2, "sites show <site>")
		v := view(*findSite(a.pos[1]), true)
		if !a.has("with-notes") {
			v.Notes = "" // imported notes often contain credentials
		}
		out(map[string]interface{}{"site": v})
	case "add":
		only(a, "name", "host", "protocol", "port", "user", "folder", "remote-path", "local-path", "auth", "key-file", "password-stdin")
		s := core.Site{
			Name: a.flags["name"], Host: a.flags["host"], User: a.flags["user"],
			Folder: a.flags["folder"], RemotePath: a.flags["remote-path"], LocalPath: a.flags["local-path"],
			KeyFile: a.flags["key-file"], Protocol: core.Protocol(a.flags["protocol"]), Auth: core.AuthType(a.flags["auth"]),
		}
		if s.Protocol == "" {
			s.Protocol = core.ProtoSFTP
		}
		if !validProto(s.Protocol) {
			fail(fmt.Errorf("invalid protocol %q", s.Protocol))
		}
		if s.Name == "" || s.Host == "" {
			fail(fmt.Errorf("--name and --host are required"))
		}
		if p := a.flags["port"]; p != "" {
			if err := setField(&s, "port", p); err != nil {
				fail(err)
			}
		}
		if s.KeyFile != "" && s.Auth == "" {
			s.Auth = core.AuthKey
		}
		if s.Auth != "" {
			if err := setField(&s, "auth", string(s.Auth)); err != nil {
				fail(err)
			}
		}
		if err := validAuth(s); err != nil {
			fail(err)
		}
		if s.Auth == core.AuthAsk && a.has("password-stdin") {
			fail(fmt.Errorf("auth=ask asks for the password every time and stores none: drop --password-stdin"))
		}
		var saved core.Site
		err := core.Update(func(st *core.Store) error {
			saved = *st.Upsert(s)
			return nil
		})
		if err != nil {
			fail(err)
		}
		if a.has("password-stdin") {
			if err := core.SetPassword(saved.ID, readSecret()); err != nil {
				fail(err)
			}
		}
		v := view(saved, true)
		v.Notes = "" // imported notes often contain credentials: `sites show --with-notes`
		out(map[string]interface{}{"site": v})
	case "set":
		only(a)
		need(a, 3, "sites set <site> key=value...")
		var saved core.Site
		err := core.Update(func(st *core.Store) error {
			s, err := st.Find(a.pos[1])
			if err != nil {
				return err
			}
			before := *s
			for _, kv := range a.pos[2:] {
				i := strings.IndexByte(kv, '=')
				if i < 0 {
					return fmt.Errorf("expected key=value, got %q", kv)
				}
				if err := setField(s, kv[:i], kv[i+1:]); err != nil {
					return err
				}
			}
			if !validProto(s.Protocol) {
				return fmt.Errorf("invalid protocol %q", s.Protocol)
			}
			if err := validAuth(*s); err != nil {
				return err
			}
			if err := cliMayChange(before, *s, core.HasPassword(s.ID)); err != nil {
				return err
			}
			core.ClearTrustIfMoved(before, s)
			saved = *s
			return nil
		})
		if err != nil {
			fail(err)
		}
		if saved.Auth == core.AuthAsk {
			core.DeletePassword(saved.ID) // "ask every time": nothing stays saved
		}
		v := view(saved, true)
		v.Notes = "" // imported notes often contain credentials: `sites show --with-notes`
		out(map[string]interface{}{"site": v})
	case "set-password":
		only(a)
		need(a, 2, "sites set-password <site>")
		s := findSite(a.pos[1])
		if s.Auth == core.AuthAsk {
			fail(fmt.Errorf("%s asks for the password every time and stores none: set auth=password first", s.FullPath()))
		}
		if err := core.SetPassword(s.ID, readSecret()); err != nil {
			fail(err)
		}
		out(map[string]interface{}{"site": s.FullPath()})
	case "rm":
		only(a)
		need(a, 2, "sites rm <site>")
		var name string
		err := core.Update(func(st *core.Store) error {
			s, err := st.Find(a.pos[1])
			if err != nil {
				return err
			}
			if s.ReadOnly || s.NoDelete {
				return fmt.Errorf("%s is protected (readOnly/noDelete): remove it from the FTPort app", s.FullPath())
			}
			name = s.FullPath()
			st.Delete(s.ID)
			return nil
		})
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"removed": name})
	default:
		fail(fmt.Errorf("unknown sites command %q", a.pos[0]))
	}
}

func folders(a args) {
	only(a)
	need(a, 1, "folders list|add|mv|rm")
	var err error
	switch a.pos[0] {
	case "list", "ls":
		st, err := core.LoadStore()
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"folders": st.Folders})
		return
	case "add":
		need(a, 2, "folders add <folder>")
		err = core.Update(func(st *core.Store) error {
			st.Folders = append(st.Folders, a.pos[1])
			return nil
		})
	case "mv":
		need(a, 3, "folders mv <from> <to>")
		err = core.Update(func(st *core.Store) error {
			st.RenameFolder(a.pos[1], a.pos[2])
			return nil
		})
	case "rm":
		need(a, 2, "folders rm <folder>")
		err = core.Update(func(st *core.Store) error { return st.DeleteFolder(a.pos[1]) })
	default:
		fail(fmt.Errorf("unknown folders command %q", a.pos[0]))
	}
	if err != nil {
		fail(err)
	}
	st, _ := core.LoadStore()
	out(map[string]interface{}{"folders": st.Folders})
}

// remotePath resolves p like the file commands do, connecting only when p is
// relative and the site has no absolute remote path (the home folder is
// needed; connecting also makes a relative remote path absolute).
func remotePath(s *core.Site, ref, p string) string {
	switch {
	case strings.HasPrefix(p, "/"):
		return path.Clean(p)
	case strings.HasPrefix(s.RemotePath, "/"):
		return path.Clean(path.Join(s.RemotePath, p))
	}
	_, c := connect(ref)
	defer c.Close()
	return core.ResolvePath(c, s, p)
}

func history(a args) {
	need(a, 2, "history log|versions|show|diff|restore <site> …")
	sub, ref := a.pos[0], a.pos[1]
	limit := 0
	if v, ok := a.flags["limit"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			fail(fmt.Errorf("--limit takes a number"))
		}
		limit = n
	}
	switch sub {
	case "log":
		only(a, "limit")
		s := findSite(ref)
		under := ""
		if len(a.pos) > 2 {
			under = remotePath(s, ref, a.pos[2])
		}
		if limit == 0 {
			limit = 50
		}
		log, err := core.HistoryLog(s.ID, under, limit)
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"site": s.FullPath(), "historyOn": core.HistoryOn(s), "commits": log})
	case "versions":
		only(a, "limit")
		need(a, 3, "history versions <site> <path>")
		s := findSite(ref)
		p := remotePath(s, ref, a.pos[2])
		vs, err := core.HistoryVersions(s.ID, p, limit)
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"site": s.FullPath(), "path": p, "historyOn": core.HistoryOn(s), "versions": vs})
	case "show":
		only(a, "rev")
		need(a, 3, "history show <site> <path> [--rev R]")
		s := findSite(ref)
		data, err := core.HistoryContent(s.ID, a.flags["rev"], remotePath(s, ref, a.pos[2]))
		if err != nil {
			fail(err)
		}
		os.Stdout.Write(data)
	case "diff":
		only(a, "rev")
		need(a, 3, "history diff <site> <path> [--rev R]")
		s := findSite(ref)
		d, err := core.HistoryDiff(s.ID, remotePath(s, ref, a.pos[2]), a.flags["rev"])
		if err != nil {
			fail(err)
		}
		out(map[string]interface{}{"path": d.Path, "rev": d.Rev, "prev": d.Prev, "binary": d.Binary, "added": d.Added, "removed": d.Removed, "truncated": d.Truncated, "diff": d.Text()})
	case "restore":
		only(a, "rev")
		need(a, 3, "history restore <site> <path> --rev R")
		rev := a.flags["rev"]
		if rev == "" {
			fail(fmt.Errorf("--rev is required: pick one from `ftport history versions`"))
		}
		s, c := connect(ref)
		defer c.Close()
		p := core.ResolvePath(c, s, a.pos[2])
		if err := core.HistoryRestore(c, s, p, rev); err != nil {
			fail(err)
		}
		out(map[string]interface{}{"restored": p, "rev": rev})
	default:
		fail(fmt.Errorf("unknown history command %q (log, versions, show, diff, restore)", sub))
	}
}
