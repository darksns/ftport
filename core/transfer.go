package core

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Progress receives byte and file counters during a transfer.
type Progress func(doneBytes, totalBytes int64, doneFiles, totalFiles int, current string)

type counter struct {
	ctx  context.Context
	n    *int64
	tick func()
}

func (c counter) add(k int) error {
	*c.n += int64(k)
	if c.tick != nil {
		c.tick()
	}
	return c.ctx.Err()
}

type countingReader struct {
	r io.Reader
	c counter
}

func (r countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if cerr := r.c.add(n); cerr != nil {
		return n, cerr
	}
	return n, err
}

type countingWriter struct {
	w io.Writer
	c counter
}

func (w countingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if cerr := w.c.add(n); cerr != nil {
		return n, cerr
	}
	return n, err
}

type plan struct {
	local, remote string
	size          int64
}

// Download copies a remote file or directory tree to local.
// If local is an existing directory the item is placed inside it.
func Download(ctx context.Context, c Client, remote, local string, prog Progress) error {
	e, err := c.Stat(remote)
	if err != nil {
		return err
	}
	if st, err := os.Stat(local); err == nil && st.IsDir() {
		local = filepath.Join(local, e.Name)
	}
	var files []plan
	var dirs []string
	var total int64
	var walk func(r, l string) error
	walk = func(r, l string) error {
		items, err := c.List(r)
		if err != nil {
			return err
		}
		dirs = append(dirs, l)
		for _, it := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			lp := filepath.Join(l, it.Name)
			if it.IsDir {
				if err := walk(it.Path, lp); err != nil {
					return err
				}
			} else {
				files = append(files, plan{lp, it.Path, it.Size})
				total += it.Size
			}
		}
		return nil
	}
	if e.IsDir {
		if err := walk(e.Path, local); err != nil {
			return err
		}
	} else {
		files = append(files, plan{local, e.Path, e.Size})
		total = e.Size
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	var done int64
	for i, f := range files {
		cur := f.remote
		tick := func() {
			if prog != nil {
				prog(done, total, i, len(files), cur)
			}
		}
		if err := os.MkdirAll(filepath.Dir(f.local), 0o755); err != nil {
			return err
		}
		tmp := f.local + ".ponte-part"
		out, err := os.Create(tmp)
		if err != nil {
			return err
		}
		err = c.Retrieve(f.remote, countingWriter{out, counter{ctx, &done, tick}})
		cerr := out.Close()
		if err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(tmp)
			return fmt.Errorf("%s: %w", f.remote, err)
		}
		if err := os.Rename(tmp, f.local); err != nil {
			return err
		}
	}
	if prog != nil {
		prog(done, total, len(files), len(files), "")
	}
	return nil
}

// Upload copies a local file or directory tree to remote.
// If remote is an existing directory the item is placed inside it.
func Upload(ctx context.Context, c Client, local, remote string, prog Progress) error {
	st, err := os.Stat(local)
	if err != nil {
		return err
	}
	if e, err := c.Stat(remote); err == nil && e.IsDir {
		remote = path.Join(remote, filepath.Base(local))
	}
	var files []plan
	var dirs []string
	var total int64
	if st.IsDir() {
		err := filepath.Walk(local, func(p string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(local, p)
			rp := path.Join(remote, filepath.ToSlash(rel))
			if fi.IsDir() {
				dirs = append(dirs, rp)
			} else if fi.Mode().IsRegular() {
				if fi.Name() == ".DS_Store" {
					return nil
				}
				files = append(files, plan{p, rp, fi.Size()})
				total += fi.Size()
			}
			return nil
		})
		if err != nil {
			return err
		}
	} else {
		files = append(files, plan{local, remote, st.Size()})
		total = st.Size()
	}
	made := map[string]bool{}
	ensure := func(d string) error {
		if made[d] {
			return nil
		}
		if err := MkdirAll(c, d); err != nil {
			return err
		}
		made[d] = true
		return nil
	}
	for _, d := range dirs {
		if err := ensure(d); err != nil {
			return err
		}
	}
	var done int64
	for i, f := range files {
		cur := f.local
		tick := func() {
			if prog != nil {
				prog(done, total, i, len(files), cur)
			}
		}
		if err := ensure(path.Dir(f.remote)); err != nil {
			return err
		}
		in, err := os.Open(f.local)
		if err != nil {
			return err
		}
		err = c.Store(f.remote, countingReader{in, counter{ctx, &done, tick}})
		in.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", f.remote, err)
		}
	}
	if prog != nil {
		prog(done, total, len(files), len(files), "")
	}
	return nil
}

// SafeLocalName strips characters that are awkward in local paths.
func SafeLocalName(s string) string {
	r := strings.NewReplacer("/", "_", ":", "_")
	return r.Replace(s)
}
