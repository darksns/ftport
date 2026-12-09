package main

import (
	"testing"

	"ftport/core"
)

func TestCLIMayNotLoosenProtection(t *testing.T) {
	base := core.Site{Host: "h.example", Protocol: core.ProtoFTPS, ReadOnly: true, NoDelete: true}
	cases := []struct {
		name    string
		change  func(*core.Site)
		hasPw   bool
		allowed bool
	}{
		{"rename", func(s *core.Site) { s.Name = "x" }, true, true},
		{"readOnly off", func(s *core.Site) { s.ReadOnly = false }, false, false},
		{"noDelete off", func(s *core.Site) { s.NoDelete = false }, false, false},
		{"insecureTLS on", func(s *core.Site) { s.InsecureTLS = true }, false, false},
		{"host with saved password", func(s *core.Site) { s.Host = "evil.example" }, true, false},
		{"host without password", func(s *core.Site) { s.Host = "new.example" }, false, true},
		{"host case only", func(s *core.Site) { s.Host = "H.example" }, true, true},
		{"to plain FTP", func(s *core.Site) { s.Protocol = core.ProtoFTP }, false, false},
		{"to SFTP", func(s *core.Site) { s.Protocol = core.ProtoSFTP }, true, true},
	}
	for _, c := range cases {
		after := base
		c.change(&after)
		if err := cliMayChange(base, after, c.hasPw); (err == nil) != c.allowed {
			t.Errorf("%s: err=%v, allowed=%v", c.name, err, c.allowed)
		}
	}
}

// A mistyped option is an error, never ignored: `--dryrun` must not run a
// real sync with deletions.
func TestUnknownOptions(t *testing.T) {
	a := parse([]string{"site", "./proj", "/public_html", "--down", "--delete", "--dryrun"})
	if bad := unknownFlags(a, "up", "down", "delete", "yes", "dry-run", "exclude", "no-atomic"); len(bad) != 1 || bad[0] != "dryrun" {
		t.Fatalf("unknown = %v", bad)
	}
	a = parse([]string{"site", "./proj", "/public_html", "--down", "--delete", "--dry-run", "--exclude", "a,b"})
	if bad := unknownFlags(a, "up", "down", "delete", "yes", "dry-run", "exclude", "no-atomic"); len(bad) != 0 {
		t.Fatalf("valid options refused: %v", bad)
	}
	if bad := unknownFlags(parse([]string{"x", "-h"})); len(bad) != 0 {
		t.Fatalf("help refused: %v", bad)
	}
}

// --yes=false must not count as --yes.
func TestBoolFlagValues(t *testing.T) {
	a := parse([]string{"site", "l", "r", "--delete=false", "--yes=false", "--down=true"})
	if a.has("delete") || a.has("yes") || !a.has("down") {
		t.Fatalf("flags %v", a.flags)
	}
}

// "rm site .." must not delete the folder that holds the site.
func TestHoldsRoot(t *testing.T) {
	for _, c := range []struct {
		p, root string
		want    bool
	}{
		{"/", "/home/u/www", true},
		{"/home/u", "/home/u/www", true},
		{"/home/u/www", "/home/u/www", true},
		{"/home/u/www/", "/home/u/www", true},
		{"/home/u/www/old", "/home/u/www", false},
		{"/home/u/www2", "/home/u/www", false},
		{"/home/u/ww", "/home/u/www", false},
		{"/tmp", "/", false},
		{"/", "/", true},
	} {
		if got := holdsRoot(c.p, c.root); got != c.want {
			t.Errorf("holdsRoot(%q, %q) = %v", c.p, c.root, got)
		}
	}
}

// readOnly=on, si, y protect the site; a value that is not on/off is an
// error, never "false".
func TestSetFieldBools(t *testing.T) {
	for _, v := range []string{"on", "si", "sì", "y", "YES", "true", "1"} {
		s := core.Site{}
		if err := setField(&s, "readOnly", v); err != nil || !s.ReadOnly {
			t.Errorf("%q: %v %v", v, s.ReadOnly, err)
		}
	}
	for _, v := range []string{"off", "no", "false", "0"} {
		s := core.Site{ReadOnly: true}
		if err := setField(&s, "readOnly", v); err != nil || s.ReadOnly {
			t.Errorf("%q: %v %v", v, s.ReadOnly, err)
		}
	}
	for _, v := range []string{"vero", "", "ture"} {
		s := core.Site{ReadOnly: true}
		if err := setField(&s, "readOnly", v); err == nil {
			t.Errorf("%q accepted (readOnly=%v)", v, s.ReadOnly)
		}
	}
	if err := setField(&core.Site{}, "auth", "passwrod"); err == nil {
		t.Error("unknown auth accepted")
	}
}

// With a relative remotePath, "rm site /home/u" (the home folder, given as an
// absolute path) holds the root too.
func TestHoldsRootRelativeRemotePath(t *testing.T) {
	home, root := "/home/u", "public_html"
	for _, p := range []string{"/home/u", "/home", "/", ".", ""} {
		if !holdsRoot(absRemote(home, p), absRemote(home, root)) {
			t.Errorf("%q does not hold %q", p, root)
		}
	}
	if holdsRoot(absRemote(home, "/home/u/other"), absRemote(home, root)) {
		t.Error("sibling refused")
	}
}

// A value option followed by another option is an error, not a value.
func TestValueFlagNeedsValue(t *testing.T) {
	a := parse([]string{"site", "l", "r", "--exclude=-x", "--limit", "5"})
	if a.flags["exclude"] != "-x" || a.flags["limit"] != "5" {
		t.Fatalf("flags %v", a.flags)
	}
}
