package core

import (
	"bufio"
	"fmt"
	"net"
	"path"
	"sort"
	"strings"
	"testing"
)

// ftpEnt is a file, folder or symlink of ftpFake.
type ftpEnt struct {
	typ    string // file | dir | link
	target string // for links: absolute path
	size   int
}

// ftpFake is a small FTP server with data connections. mlsd turns on
// MLST/MLSD with ProFTPD's facts for links; listA says how LIST -a is taken:
// "ok" (vsftpd: -a adds dot files), "error" (rejected), "path" (taken as a
// folder name, so nothing is listed). Without -a, dot files are not listed.
type ftpFake struct {
	mlsd  bool
	listA string
	ents  map[string]ftpEnt
}

func (f *ftpFake) resolve(p string) (ftpEnt, bool) {
	e, ok := f.ents[path.Clean(p)]
	for i := 0; ok && e.typ == "link" && i < 5; i++ {
		e, ok = f.ents[e.target]
	}
	return e, ok
}

func (f *ftpFake) children(dir string) []string {
	var out []string
	for p := range f.ents {
		if p != "/" && path.Dir(p) == path.Clean(dir) {
			out = append(out, path.Base(p))
		}
	}
	sort.Strings(out)
	return out
}

func (f *ftpFake) facts(p string) string {
	e := f.ents[p]
	switch e.typ {
	case "dir":
		return "type=dir;size=4096;modify=20240101000000;"
	case "link":
		return fmt.Sprintf("type=OS.unix=symlink;size=%d;modify=20240101000000;", len(e.target))
	}
	return fmt.Sprintf("type=file;size=%d;modify=20240101000000;", e.size)
}

func (f *ftpFake) lsLine(name string, e ftpEnt) string {
	switch e.typ {
	case "dir":
		return "drwxr-xr-x 1 u g 4096 Jan 01 2024 " + name
	case "link":
		return fmt.Sprintf("lrwxrwxrwx 1 u g %d Jan 01 2024 %s -> %s", len(e.target), name, e.target)
	}
	return fmt.Sprintf("-rw-r--r-- 1 u g %d Jan 01 2024 %s", e.size, name)
}

func (f *ftpFake) start(t *testing.T) *Site {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return &Site{Protocol: ProtoFTP, Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "u"}
}

func (f *ftpFake) serve(conn net.Conn) {
	defer conn.Close()
	w := func(s string) { conn.Write([]byte(s + "\r\n")) }
	w("220 fake")
	var data net.Listener
	send := func(lines []string) {
		dc, err := data.Accept()
		data.Close()
		if err != nil {
			return
		}
		w("150 here")
		for _, l := range lines {
			dc.Write([]byte(l + "\r\n"))
		}
		dc.Close()
		w("226 done")
	}
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		cmd, arg, _ := strings.Cut(sc.Text(), " ")
		switch strings.ToUpper(cmd) {
		case "USER":
			w("331 pw")
		case "PASS":
			w("230 in")
		case "FEAT":
			feats := "211-Features:\r\n SIZE\r\n MDTM\r\n"
			if f.mlsd {
				feats += " MLST type*;size*;modify*;\r\n"
			}
			w(feats + "211 End")
		case "TYPE", "OPTS":
			w("200 ok")
		case "PWD":
			w(`257 "/" is current`)
		case "CWD":
			if e, ok := f.resolve(arg); ok && e.typ == "dir" {
				w("250 ok")
			} else {
				w("550 not a folder")
			}
		case "SIZE":
			if e, ok := f.resolve(arg); ok && e.typ == "file" {
				w(fmt.Sprintf("213 %d", e.size))
			} else {
				w("550 no")
			}
		case "MDTM":
			if e, ok := f.resolve(arg); ok && e.typ == "file" {
				w("213 20240101000000")
			} else {
				w("550 no")
			}
		case "MLST":
			if _, ok := f.ents[path.Clean(arg)]; ok && f.mlsd {
				w("250-Listing\r\n " + f.facts(path.Clean(arg)) + " " + arg + "\r\n250 End")
			} else {
				w("550 no")
			}
		case "PASV":
			data, _ = net.Listen("tcp", "127.0.0.1:0")
			p := data.Addr().(*net.TCPAddr).Port
			w(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", p/256, p%256))
		case "MLSD":
			var lines []string
			for _, n := range f.children(arg) {
				lines = append(lines, f.facts(path.Join(arg, n))+" "+n)
			}
			send(lines)
		case "LIST":
			all := false
			if rest, ok := strings.CutPrefix(arg, "-a"); ok {
				switch f.listA {
				case "error":
					data.Close()
					w("501 unknown option")
					continue
				case "path":
					send(nil) // "-a /site" is not a folder: nothing
					continue
				}
				all, arg = true, strings.TrimSpace(rest)
			}
			var lines []string
			if all {
				lines = append(lines, f.lsLine(".", ftpEnt{typ: "dir"}), f.lsLine("..", ftpEnt{typ: "dir"}))
			}
			for _, n := range f.children(arg) {
				if all || !strings.HasPrefix(n, ".") {
					lines = append(lines, f.lsLine(n, f.ents[path.Join(arg, n)]))
				}
			}
			send(lines)
		case "QUIT":
			w("221 bye")
			return
		default:
			w("502 no")
		}
	}
}

func siteFiles() map[string]ftpEnt {
	return map[string]ftpEnt{
		"/":                          {typ: "dir"},
		"/public_html":               {typ: "dir"},
		"/public_html/index.php":     {typ: "file", size: 5},
		"/public_html/.htaccess":     {typ: "file", size: 9},
		"/public_html/.well-known":   {typ: "dir"},
		"/www":                       {typ: "link", target: "/public_html"},
		"/shared.php":                {typ: "file", size: 1234},
		"/public_html/wp-config.php": {typ: "link", target: "/shared.php"},
	}
}

// ProFTPD lists symlinks in MLSD as type=OS.unix=symlink: they are links, a
// link to a folder is a folder, and Stat gives the size of the file a link
// points to, not the length of its target path.
func TestFTPMLSDSymlinks(t *testing.T) {
	f := &ftpFake{mlsd: true, ents: siteFiles()}
	c, err := dialFTP(f.start(t), "p")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	list, err := c.List("/")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Entry{}
	for _, e := range list {
		got[e.Name] = e
	}
	if e := got["www"]; !e.IsLink || !e.IsDir {
		t.Errorf("www: %+v", e)
	}
	if e, err := Lstat(c, "/public_html/wp-config.php"); err != nil || !e.IsLink || e.IsDir {
		t.Errorf("Lstat wp-config.php: %+v %v", e, err)
	}
	if e, err := c.Stat("/public_html/wp-config.php"); err != nil || e.Size != 1234 {
		t.Errorf("Stat wp-config.php: %+v %v", e, err)
	}
	if e, err := c.Stat("/www"); err != nil || !e.IsDir {
		t.Errorf("Stat www: %+v %v", e, err)
	}
}

// Without MLSD, hidden files are listed with LIST -a; a server that rejects
// -a or ignores it falls back to plain LIST, and Exists still finds a hidden
// file through SIZE (or CWD for a folder), so nothing replaces it.
func TestFTPHiddenFiles(t *testing.T) {
	for _, mode := range []string{"ok", "error", "path"} {
		t.Run(mode, func(t *testing.T) {
			f := &ftpFake{listA: mode, ents: siteFiles()}
			c, err := dialFTP(f.start(t), "p")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for i := 0; i < 2; i++ { // the second time with what it learnt
				list, err := c.List("/public_html")
				if err != nil {
					t.Fatal(err)
				}
				names := map[string]bool{}
				for _, e := range list {
					names[e.Name] = true
				}
				if !names["index.php"] || names["."] || names[".."] || (mode == "ok") != names[".htaccess"] {
					t.Errorf("listing %d: %v", i, names)
				}
			}
			for _, p := range []string{"/public_html/.htaccess", "/public_html/.well-known"} {
				if ok, err := Exists(c, p); err != nil || !ok {
					t.Errorf("Exists(%s) = %v %v", p, ok, err)
				}
			}
			if ok, err := Exists(c, "/public_html/new.php"); err != nil || ok {
				t.Errorf("Exists(new.php) = %v %v", ok, err)
			}
			if e, err := c.Stat("/www"); err != nil || !e.IsDir || !e.IsLink {
				t.Errorf("Stat www: %+v %v", e, err)
			}
		})
	}
}
