package core

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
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
	// ones to folders): nothing is copied over them or inside them, and what
	// sits at the same path on the other side is never deleted, since it is
	// not missing, only not compared.
	links map[string]bool
}

func newTree() tree {
	return tree{files: map[string]Entry{}, dirs: map[string]bool{}, links: map[string]bool{}}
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

func walkLocal(root string, ex []string) (tree, error) {
	t := newTree()
	st, err := os.Stat(root)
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
			return err
		}
		if p == root {
			return nil
		}
		if excluded(fi.Name(), ex) {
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
				t.files[r] = e
			}
		}
		return nil
	}
	return t, true, walk(root, "")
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
	if err != nil && !(direction == "down" && os.IsNotExist(err)) {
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
			for _, rel := range sortedFiles(rt.files) {
				if _, ok := lt.files[rel]; !ok && !underMissingDir(rel, lt.dirs, rt.dirs) && !under(rel, lt.links) {
					items = append(items, Item{Action: "delete-remote", Rel: rel, Remote: rp(rel), Reason: "non esiste in locale"})
				}
			}
			for _, d := range sorted(rt.dirs) {
				if !lt.dirs[d] && (lt.dirs[parentRel(d)] || parentRel(d) == "") && !under(d, lt.links) {
					items = append(items, Item{Action: "delete-remote", Rel: d + "/", Remote: rp(d), Reason: "cartella non esiste in locale"})
				}
			}
		}
		return items, nil
	}

	// down
	if _, err := os.Stat(local); err != nil {
		items = append(items, Item{Action: "mkdir-local", Local: local, Rel: "."})
	}
	for _, d := range sorted(rt.dirs) {
		if !lt.dirs[d] && !under(d, lt.links) {
			items = append(items, Item{Action: "mkdir-local", Local: lp(d), Rel: d})
		}
	}
	for _, rel := range sortedFiles(rt.files) {
		if under(rel, lt.links) {
			continue // a download would replace the link with a plain file
		}
		r := rt.files[rel]
		l, ok := lt.files[rel]
		if do, why := needsTransfer(PolicyChanged, r.Size, r.ModTime, ok, l.Size, l.ModTime, true); do {
			items = append(items, Item{Action: "download", Rel: rel, Local: lp(rel), Remote: r.Path, Size: r.Size, Mod: r.ModTime, Reason: why})
		}
	}
	if del {
		for _, rel := range sortedFiles(lt.files) {
			if _, ok := rt.files[rel]; !ok && !underMissingDir(rel, rt.dirs, lt.dirs) && !under(rel, rt.links) {
				items = append(items, Item{Action: "delete-local", Rel: rel, Local: lp(rel), Reason: "non esiste sul server"})
			}
		}
		for _, d := range sorted(lt.dirs) {
			if !rt.dirs[d] && (rt.dirs[parentRel(d)] || parentRel(d) == "") && !under(d, rt.links) {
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
