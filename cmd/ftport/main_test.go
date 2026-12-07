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
