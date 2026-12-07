package main

import (
	"errors"
	"net"
	"net/textproto"
	"strings"
	"testing"

	"ftport/core"

	"github.com/zalando/go-keyring"
)

// Only an FTP 530 reply asks for the password again, not a "530" that is part
// of a file name.
func TestFriendlyNeedsPassword(t *testing.T) {
	if err := friendly(errors.New("/uploads/IMG_1530.jpg: 550 Permission denied")); strings.HasPrefix(err.Error(), "NEED_PASSWORD") {
		t.Fatalf("file name taken for a login error: %v", err)
	}
	if err := friendly(&textproto.Error{Code: 530, Msg: "Login incorrect."}); !strings.HasPrefix(err.Error(), "NEED_PASSWORD") {
		t.Fatalf("530 reply: %v", err)
	}
	if err := friendly(errors.New("ssh: handshake failed: ssh: unable to authenticate, attempted methods [none password]")); !strings.HasPrefix(err.Error(), "NEED_PASSWORD") {
		t.Fatalf("ssh auth: %v", err)
	}
}

func addSite(t *testing.T, s core.Site) core.Site {
	t.Helper()
	var saved core.Site
	if err := core.Update(func(st *core.Store) error { saved = *st.Upsert(s); return nil }); err != nil {
		t.Fatal(err)
	}
	return saved
}

// A password saved in the Keychain replaces one typed earlier without
// "remember": the old session password must not be used any more.
func TestRememberedPasswordWins(t *testing.T) {
	keyring.MockInit()
	t.Setenv("FTPORT_HOME", t.TempDir())
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close() // connections are refused: only the password handling matters
	s := addSite(t, core.Site{Name: "a", Host: "127.0.0.1", Port: port, Protocol: core.ProtoFTP, User: "u"})
	a := NewApp()
	a.Connect(s.ID, "wrong", false)
	if a.sessionPassword(s.ID) != "wrong" {
		t.Fatal("session password not kept")
	}
	a.Connect(s.ID, "right", true)
	if pw := a.sessionPassword(s.ID); pw != "" {
		t.Fatalf("session password %q still overrides the Keychain", pw)
	}
	if pw, _ := core.GetPassword(s.ID); pw != "right" {
		t.Fatalf("Keychain has %q", pw)
	}
}

// A sync with deletions starts only after its preview.
func TestSyncWithDeleteNeedsPreview(t *testing.T) {
	t.Setenv("FTPORT_HOME", t.TempDir())
	s := addSite(t, core.Site{Name: "a", Host: "h", Protocol: core.ProtoSFTP})
	a := NewApp()
	err := a.SyncStart(SyncRequest{SiteID: s.ID, Local: t.TempDir(), Remote: "/x", Direction: "down", Delete: true})
	if err == nil {
		t.Fatal("sync with deletions started without a preview")
	}
}
