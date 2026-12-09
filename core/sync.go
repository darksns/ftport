package core

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// SyncSummary counts what a sync plan would do.
type SyncSummary struct {
	Transfers int    `json:"transfers"`
	Bytes     int64  `json:"bytes"`
	Deletes   int    `json:"deletes"`
	Mkdirs    int    `json:"mkdirs"`
	Items     []Item `json:"items"`
}

func Summarize(items []Item) SyncSummary {
	s := SyncSummary{Items: items}
	if s.Items == nil {
		s.Items = []Item{}
	}
	for _, it := range items {
		switch it.Action {
		case "upload", "download":
			s.Transfers++
			s.Bytes += it.Size
		case "delete-remote", "delete-local":
			s.Deletes++
		default:
			s.Mkdirs++
		}
	}
	return s
}

type tree struct {
	files map[string]Entry // rel path → entry
	dirs  map[string]bool
	// links are symlinks the sync does not follow (all local ones, remote
	// ones to folders, remote ones whose target is missing): nothing is
	// copied over them or inside them, and what sits at the same path on the
	// other side is never deleted, since it is not missing, only not compared.
	links map[string]bool
	// held are the folders that contain, at any depth, something the user
	// excluded (.git, *.env…): a sync never deletes them as a whole, which
	// would take the excluded files with them, only what is inside them.
	held map[string]bool
}

func newTree() tree {
	return tree{files: map[string]Entry{}, dirs: map[string]bool{}, links: map[string]bool{}, held: map[string]bool{}}
}

// hold marks dir (a rel path, "" for the root) and its parents as holding an
// excluded entry called name. Junk (.DS_Store, FTPort's temporary copies)
// keeps no folder: it goes with the folder it is in.
func (t tree) hold(dir, name string) {
	if junk(name) {
		return
	}
	for d := dir; d != ""; d = parentRel(d) {
		t.held[d] = true
	}
}

// keep returns dirs plus the folders in held: the folders a sync with
// deletions must leave in place.
func keep(dirs, held map[string]bool, key func(string) string) map[string]bool {
	out := map[string]bool{}
	for d := range dirs {
		out[d] = true
	}
	for d := range held {
		out[key(d)] = true
	}
	return out
}

// under reports whether rel is one of the paths in set or lies inside one.
func under(rel string, set map[string]bool) bool {
	for d := rel; d != ""; d = parentRel(d) {
		if set[d] {
			return true
		}
	}
	return false
}

// errNoLocalRoot is returned by walkLocal when the local folder is missing.
var errNoLocalRoot = errors.New("la cartella locale non esiste")

func walkLocal(root string, ex []string) (tree, error) {
	t := newTree()
	st, err := os.Stat(root)
	if os.IsNotExist(err) {
		return t, fmt.Errorf("%s: %w", root, errNoLocalRoot)
	}
	if err != nil {
		return t, err
	}
	if !st.IsDir() {
		return t, fmt.Errorf("%s is not a folder", root)
	}
	// Walk does not enter a root that is a symlink (~/Sites/x -> elsewhere):
	// the folder would look empty, and a sync with deletions would empty the
	// server. Walk the folder it points to.
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	err = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			if p != root && os.IsNotExist(err) {
				// deleted while we walk (an editor's swap file, a build):
				// skip it and go on, a partial tree would leave the links
				// after it unprotected
				return nil
			}
			return err
		}
		if p == root {
			return nil
		}
		if excluded(fi.Name(), ex) {
			dir, _ := filepath.Rel(root, filepath.Dir(p))
			if dir = filepath.ToSlash(dir); dir == "." {
				dir = ""
			}
			t.hold(dir, fi.Name())
			if fi.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if fi.Mode()&os.ModeSymlink != 0 {
			t.links[rel] = true
		} else if fi.IsDir() {
			t.dirs[rel] = true
		} else if fi.Mode().IsRegular() {
			t.files[rel] = Entry{Name: fi.Name(), Path: p, Size: fi.Size(), ModTime: fi.ModTime()}
		}
		return nil
	})
	return t, err
}

// walkRemote reads the remote tree. It reports exists=false only when the
// server says root is not there: any other error (a dropped connection, no
// permission) stops the plan, because an empty tree would mean "delete
// everything" for a sync down with deletions.
func walkRemote(c Client, root string, ex []string) (tree, bool, error) {
	t := newTree()
	if e, err := c.Stat(root); errors.Is(err, ErrNotFound) {
		return t, false, nil // does not exist yet
	} else if err != nil {
		return t, false, err
	} else if !e.IsDir {
		return t, true, fmt.Errorf("%s is not a folder", root)
	}
	var walk func(dir, rel string) error
	walk = func(dir, rel string) error {
		list, err := c.List(dir)
		if err != nil {
			return err
		}
		for _, e := range list {
			if excluded(e.Name, ex) {
				t.hold(rel, e.Name)
				continue
			}
			r := path.Join(rel, e.Name)
			if e.IsDir {
				if e.IsLink {
					t.links[r] = true
					continue
				}
				t.dirs[r] = true
				if err := walk(e.Path, r); err != nil {
					return err
				}
			} else {
				if e.IsLink {
					// compare the file it points to: the listing gives the
					// link's own size, the length of the path it points to,
					// so the file would be copied again at every sync
					st, err := c.Stat(e.Path)
					if err != nil {
						// the file it points to is missing (or unreadable):
						// a download would fail at every sync, an upload
						// would write through the link
						t.links[r] = true
						continue
					}
					e.Size, e.ModTime = st.Size, st.ModTime
				}
				t.files[r] = e
			}
		}
		return nil
	}
	return t, true, walk(root, "")
}

// typeClash returns an error if some path is a file on one side and a folder
// on the other. Copying would put a file in place of a folder (or the
// opposite) and a deletion would then remove what was just copied.
func typeClash(files map[string]Entry, dirs map[string]bool, otherFiles map[string]Entry, otherDirs map[string]bool, key func(string) string, skip func(string) bool) error {
	of := map[string]bool{}
	for rel := range otherFiles {
		of[key(rel)] = true
	}
	od := map[string]bool{}
	for rel := range otherDirs {
		od[key(rel)] = true
	}
	var bad []string
	for rel := range files {
		if od[key(rel)] && !skip(rel) {
			bad = append(bad, rel)
		}
	}
	for rel := range dirs {
		if of[key(rel)] && !skip(rel) {
			bad = append(bad, rel)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	more := ""
	if len(bad) > 3 {
		more = fmt.Sprintf(" e altri %d", len(bad)-3)
		bad = bad[:3]
	}
	return fmt.Errorf("%s%s: file da una parte e cartella dall'altra; rinomina o elimina uno dei due prima di sincronizzare", strings.Join(bad, ", "), more)
}

// existingAncestor returns p or its nearest parent that exists.
func existingAncestor(p string) string {
	for {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		p = parent
	}
}

// foldName is the key under which a case-insensitive Mac volume stores rel:
// "Images/Logo.PNG" and "images/logo.png" are the same file there, and so
// are the composed and decomposed forms of "à".
func foldName(rel string) string { return strings.ToLower(norm.NFC.String(rel)) }

// serverNames gives the local tree of a sync up the names the server already
// uses for the same files and folders: a name that differs only in Unicode
// form ("perché" decomposed on the Mac, composed on the server) or, on a
// server that does not tell case apart (IIS; Stat confirms it), only in case.
// With the Mac's names the file would be uploaded a second time next to the
// server's copy, and with deletions the server's copy (on such a server, the
// file just uploaded) deleted.
func serverNames(c Client, remote string, lt, rt tree) (tree, error) {
	children := map[string]map[string][]string{} // remote dir → folded name → names
	exists := map[string]bool{}
	add := func(rel string) {
		exists[rel] = true
		d := parentRel(rel)
		if children[d] == nil {
			children[d] = map[string][]string{}
		}
		k := foldName(path.Base(rel))
		children[d][k] = append(children[d][k], path.Base(rel))
	}
	for rel := range rt.files {
		add(rel)
	}
	for rel := range rt.dirs {
		add(rel)
	}
	for rel := range rt.links {
		add(rel)
	}
	if len(exists) == 0 {
		return lt, nil
	}
	mapped := map[string]string{"": ""}
	var name func(rel string) string
	name = func(rel string) string {
		if m, ok := mapped[rel]; ok {
			return m
		}
		dir := name(parentRel(rel))
		base := path.Base(rel)
		out := path.Join(dir, base)
		if !exists[out] {
			var twin string
			for _, n := range children[dir][foldName(base)] {
				if norm.NFC.String(n) == norm.NFC.String(base) {
					twin = n
					break
				}
			}
			if twin == "" && len(children[dir][foldName(base)]) == 1 {
				if _, err := c.Stat(path.Join(remote, out)); err == nil {
					twin = children[dir][foldName(base)][0] // the server ignores case
				}
			}
			if twin != "" {
				out = path.Join(dir, twin)
			}
		}
		mapped[rel] = out
		return out
	}
	t := newTree()
	from := map[string]string{}
	claim := func(local, srv string) error {
		if other, ok := from[srv]; ok && other != local {
			return fmt.Errorf("%s e %s in locale sono lo stesso file sul server (%s)", other, local, srv)
		}
		from[srv] = local
		return nil
	}
	for rel, e := range lt.files {
		n := name(rel)
		if err := claim(rel, n); err != nil {
			return t, err
		}
		t.files[n] = e
	}
	for rel := range lt.dirs {
		n := name(rel)
		if err := claim(rel, n); err != nil {
			return t, err
		}
		t.dirs[n] = true
	}
	for rel := range lt.links {
		n := name(rel)
		if err := claim(rel, n); err != nil {
			return t, err
		}
		t.links[n] = true
	}
	return t, nil
}

// PlanSync compares a local folder with a remote folder.
// direction "up" makes remote like local, "down" makes local like remote.
// Files are copied when missing or different (size or date); with del, files
// that exist only on the destination are deleted.
func PlanSync(c Client, local, remote, direction string, del bool, ex []string) ([]Item, error) {
	if ex == nil {
		ex = DefaultSyncExcludes
	}
	lt, err := walkLocal(local, ex)
	if err != nil && !(direction == "down" && errors.Is(err, errNoLocalRoot)) {
		return nil, err
	}
	rt, rexists, err := walkRemote(c, remote, ex)
	if err != nil {
		return nil, err
	}
	if direction == "down" && !rexists {
		// nothing to copy, and with deletions a typo in the remote path
		// would empty the local folder
		return nil, missingRemote{remote}
	}
	var items []Item
	sorted := func(m map[string]bool) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	sortedFiles := func(m map[string]Entry) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	lp := func(rel string) string { return filepath.Join(local, filepath.FromSlash(rel)) }
	rp := func(rel string) string { return path.Join(remote, rel) }

	if direction == "up" {
		if lt, err = serverNames(c, remote, lt, rt); err != nil {
			return nil, err
		}
		same := func(rel string) string { return rel }
		if err := typeClash(lt.files, lt.dirs, rt.files, rt.dirs, same, func(rel string) bool { return under(rel, rt.links) }); err != nil {
			return nil, err
		}
		// deletions go first: on a server that does not tell "Logo.png" from
		// "logo.png" apart, deleting the old name after uploading the new one
		// would delete the file just uploaded. Elsewhere the two are
		// different paths and the order does not matter.
		var dels []Item
		exact := ExactTimes(c)
		if !rexists {
			items = append(items, Item{Action: "mkdir-remote", Remote: remote, Rel: "."})
		}
		for _, d := range sorted(lt.dirs) {
			if !rt.dirs[d] && !under(d, rt.links) {
				items = append(items, Item{Action: "mkdir-remote", Remote: rp(d), Rel: d})
			}
		}
		for _, rel := range sortedFiles(lt.files) {
			if under(rel, rt.links) {
				continue
			}
			l := lt.files[rel]
			r, ok := rt.files[rel]
			if do, why := needsTransfer(PolicyChanged, l.Size, l.ModTime, ok, r.Size, r.ModTime, exact); do {
				it := Item{Action: "upload", Rel: rel, Local: l.Path, Remote: rp(rel), Size: l.Size, Mod: l.ModTime, Reason: why}
				if ok {
					e := r
					it.exists = &e
				}
				items = append(items, it)
			}
		}
		if del {
			kept := keep(lt.dirs, rt.held, same)
			for _, rel := range sortedFiles(rt.files) {
				if _, ok := lt.files[rel]; !ok && !underMissingDir(rel, kept, rt.dirs) && !under(rel, lt.links) {
					dels = append(dels, Item{Action: "delete-remote", Rel: rel, Remote: rp(rel), Reason: "non esiste in locale"})
				}
			}
			for _, d := range sorted(rt.dirs) {
				if !kept[d] && (kept[parentRel(d)] || parentRel(d) == "") && !under(d, lt.links) {
					dels = append(dels, Item{Action: "delete-remote", Rel: d + "/", Remote: rp(d), Reason: "cartella non esiste in locale"})
				}
			}
		}
		return append(dels, items...), nil
	}

	// down. Names are compared as the Mac volume does: after a rename on the
	// server that only changes the case (Images/ → images/) the local copy
	// on a case-insensitive volume is the same folder, not one to delete
	// once the "new" one has been downloaded into it. Every Mac volume
	// (APFS, HFS+) also treats the composed and decomposed forms of "à" as
	// one name.
	key := func(rel string) string { return norm.NFC.String(rel) }
	if caseInsensitive(existingAncestor(local)) {
		key = foldName
	}
	// sameName tells a rename on the server from the same name in another
	// Unicode form, which HFS+ always stores decomposed
	sameName := func(a, b string) bool { return norm.NFC.String(path.Base(a)) == norm.NFC.String(path.Base(b)) }
	keys := func(m map[string]bool) map[string]bool {
		out := map[string]bool{}
		for k := range m {
			out[key(k)] = true
		}
		return out
	}
	ldirs, rdirs, llinks, rlinks := keys(lt.dirs), keys(rt.dirs), keys(lt.links), keys(rt.links)
	ldirNames := map[string]string{} // key → local rel
	for rel := range lt.dirs {
		ldirNames[key(rel)] = rel
	}
	lfiles := map[string]string{} // key → local rel
	for rel := range lt.files {
		lfiles[key(rel)] = rel
	}
	rfiles := map[string]string{}
	for _, rel := range sortedFiles(rt.files) {
		if other, ok := rfiles[key(rel)]; ok {
			return nil, fmt.Errorf("%s e %s sul server diventerebbero lo stesso file su questo Mac, che non distingue maiuscole e minuscole né le forme Unicode di uno stesso nome", other, rel)
		}
		rfiles[key(rel)] = rel
	}
	if err := typeClash(rt.files, rt.dirs, lt.files, lt.dirs, key, func(rel string) bool { return under(key(rel), llinks) }); err != nil {
		return nil, err
	}
	if _, err := os.Stat(local); err != nil {
		items = append(items, Item{Action: "mkdir-local", Local: local, Rel: "."})
	}
	for _, d := range sorted(rt.dirs) {
		if under(key(d), llinks) {
			continue
		}
		if lrel, ok := ldirNames[key(d)]; !ok {
			items = append(items, Item{Action: "mkdir-local", Local: lp(d), Rel: d})
		} else if !sameName(lrel, d) {
			// renamed on the server changing only the case: the local folder
			// takes the new name, or a sync up would put the old one back.
			// Parents come first, so its own parent already has the new name.
			items = append(items, Item{Action: "mkdir-local", Local: lp(d), Rel: d, Reason: "nome cambiato sul server",
				renameFrom: filepath.Join(filepath.Dir(lp(d)), path.Base(lrel))})
		}
	}
	for _, rel := range sortedFiles(rt.files) {
		if under(key(rel), llinks) {
			continue // a download would replace the link with a plain file
		}
		r := rt.files[rel]
		lrel, ok := lfiles[key(rel)]
		l := lt.files[lrel]
		renamed := ok && !sameName(lrel, rel)
		do, why := needsTransfer(PolicyChanged, r.Size, r.ModTime, ok, l.Size, l.ModTime, true)
		if !do && renamed {
			// renamed on the server changing only the case: the content is
			// the same, but the copy takes the new name, or a sync up would
			// put the old one back
			do, why = true, "nome cambiato sul server"
		}
		if do {
			it := Item{Action: "download", Rel: rel, Local: lp(rel), Remote: r.Path, Size: r.Size, Mod: r.ModTime, Reason: why}
			if renamed {
				it.renameFrom = lp(lrel) // take the server's case
			}
			items = append(items, it)
		}
	}
	if del {
		kept := keep(rdirs, lt.held, key)
		for _, rel := range sortedFiles(lt.files) {
			k := key(rel)
			if _, ok := rfiles[k]; !ok && !underMissingDir(k, kept, ldirs) && !under(k, rlinks) {
				items = append(items, Item{Action: "delete-local", Rel: rel, Local: lp(rel), Reason: "non esiste sul server"})
			}
		}
		for _, d := range sorted(lt.dirs) {
			k := key(d)
			if !kept[k] && (kept[parentRel(k)] || parentRel(k) == "") && !under(k, rlinks) {
				items = append(items, Item{Action: "delete-local", Rel: d + "/", Local: lp(d), Reason: "cartella non esiste sul server"})
			}
		}
	}
	return items, nil
}

// missingRemote is the error of a sync down from a folder that is not there.
type missingRemote struct{ dir string }

func (e missingRemote) Error() string { return "la cartella remota " + e.dir + " non esiste" }
func (e missingRemote) Unwrap() error { return ErrNotFound }

// DeleteKeys lists the deletions of a plan, one key per item.
func DeleteKeys(items []Item) []string {
	out := []string{}
	for _, it := range items {
		if it.Action == "delete-remote" || it.Action == "delete-local" {
			out = append(out, it.Action+" "+it.Rel)
		}
	}
	return out
}

// UnapprovedDeletes returns the deletions in items that are not among
// approved, the ones the user saw in the preview. A sync is planned again
// when it starts, and must not delete anything the user did not see.
func UnapprovedDeletes(items []Item, approved []string) []string {
	ok := map[string]bool{}
	for _, k := range approved {
		ok[k] = true
	}
	var out []string
	for _, k := range DeleteKeys(items) {
		if !ok[k] {
			out = append(out, k)
		}
	}
	return out
}

func parentRel(rel string) string {
	d := path.Dir(rel)
	if d == "." {
		return ""
	}
	return d
}

// underMissingDir reports whether rel sits inside a folder that will be
// deleted as a whole (missing on the source side), so it needs no own step.
func underMissingDir(rel string, srcDirs, dstDirs map[string]bool) bool {
	for d := parentRel(rel); d != ""; d = parentRel(d) {
		if dstDirs[d] && !srcDirs[d] {
			return true
		}
	}
	return false
}
