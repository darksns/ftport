package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ftport/core"

	"github.com/zalando/go-keyring"
)

// fakeClient is a connection whose Close can hang, like an FTP client stuck
// in an operation that holds its lock. Calling any other method panics.
type fakeClient struct {
	core.Client
	hang   chan struct{} // Close waits for it to be closed, if not nil
	closed chan struct{}
}

func newFake(hang bool) *fakeClient {
	f := &fakeClient{closed: make(chan struct{})}
	if hang {
		f.hang = make(chan struct{})
	}
	return f
}

func (f *fakeClient) Close() error {
	if f.hang != nil {
		<-f.hang
	}
	close(f.closed)
	return nil
}

func (f *fakeClient) wasClosed(wait time.Duration) bool {
	select {
	case <-f.closed:
		return true
	case <-time.After(wait):
		return false
	}
}

// within fails the test if fn does not return in time.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked", what)
	}
}

// A connection whose Close hangs must not block dropping it, nor anything
// that needs the App's lock afterwards, nor quitting.
func TestDropConnDoesNotWaitForClose(t *testing.T) {
	t.Setenv("FTPORT_HOME", t.TempDir())
	a := NewApp()
	stuck := newFake(true)
	defer close(stuck.hang)
	a.conns["x"] = stuck
	within(t, time.Second, "dropConn", func() { a.dropConn("x") })
	within(t, time.Second, "the App lock", func() { a.sessionPassword("x") })
	if a.conns["x"] != nil {
		t.Fatal("connection still kept")
	}

	other := newFake(true)
	defer close(other.hang)
	a.conns["y"] = other
	old := closeWait
	closeWait = 100 * time.Millisecond
	defer func() { closeWait = old }()
	within(t, time.Second, "shutdown", func() { a.shutdown(context.Background()) })
}

// A retry after a failure drops only the connection that failed: one that
// another call put in its place meanwhile is kept, and used.
func TestWithClientRetryKeepsNewConnection(t *testing.T) {
	t.Setenv("FTPORT_HOME", t.TempDir())
	s := addSite(t, core.Site{Name: "a", Host: "h", Protocol: core.ProtoSFTP})
	a := NewApp()
	failed, fresh := newFake(false), newFake(false)
	a.conns[s.ID] = failed
	var used []core.Client
	err := a.withClient(s.ID, func(_ *core.Site, c core.Client) error {
		used = append(used, c)
		if c == failed {
			a.mu.Lock()
			a.conns[s.ID] = fresh // a concurrent call reconnected
			a.mu.Unlock()
			return errors.New("connection reset by peer")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(used) != 2 || used[1] != fresh {
		t.Fatalf("retry used %v, want the new connection", used)
	}
	if a.conns[s.ID] != fresh {
		t.Fatal("the new connection was dropped")
	}
	if !failed.wasClosed(time.Second) {
		t.Fatal("the failed connection was not closed")
	}
	if fresh.wasClosed(50 * time.Millisecond) {
		t.Fatal("the new connection was closed")
	}
}

// The edit dialog sends the site as it was when it opened: what it does not
// edit and changed meanwhile (a key accepted on connect, the backup prompt
// answered) is not reverted; a new host still clears the trust.
func TestSaveSiteKeepsFieldsOutsideTheDialog(t *testing.T) {
	keyring.MockInit()
	t.Setenv("FTPORT_HOME", t.TempDir())
	snap := addSite(t, core.Site{Name: "a", Host: "h", Protocol: core.ProtoSFTP, ImportedFrom: "filezilla:1"})
	if err := core.Update(func(st *core.Store) error {
		x, err := st.Find(snap.ID)
		if err != nil {
			return err
		}
		x.TrustedHostKey, x.TrustedCert, x.BackupAsked, x.LocalPath = "ssh-ed25519 SHA256:abc", "ff", true, "/tmp/bk"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	d := snap
	d.Notes, d.ReadOnly, d.LocalPath = "note", true, "/tmp/bk" // the dialog sent the current local folder
	saved, err := a.SaveSite(d, "")
	if err != nil {
		t.Fatal(err)
	}
	if saved.TrustedHostKey == "" || saved.TrustedCert == "" || !saved.BackupAsked || saved.ImportedFrom != "filezilla:1" {
		t.Fatalf("fields outside the dialog reverted: %+v", saved)
	}
	if saved.Notes != "note" || !saved.ReadOnly || saved.LocalPath != "/tmp/bk" {
		t.Fatalf("dialog fields not saved: %+v", saved)
	}

	d.Host = "other"
	saved, err = a.SaveSite(d, "")
	if err != nil {
		t.Fatal(err)
	}
	if saved.TrustedHostKey != "" || saved.TrustedCert != "" {
		t.Fatalf("trust kept for a new host: %+v", saved)
	}
	if !saved.BackupAsked || saved.ImportedFrom != "filezilla:1" {
		t.Fatalf("fields outside the dialog reverted: %+v", saved)
	}
}

// Errors of queue jobs and edit sessions reach the UI like the others: a
// missing password is NEED_PASSWORD, not the CLI's hint.
func TestErrorText(t *testing.T) {
	need := core.ErrNeedsSecret.Error()
	for in, want := range map[string]string{
		need:                           "NEED_PASSWORD",
		"connect: " + need:             "NEED_PASSWORD",
		need + ": la chiave è cifrata": "NEED_PASSWORD: la chiave è cifrata",
		"stat /x: no such file":        "stat /x: no such file",
		"":                             "",
	} {
		if got := errorText(in); got != want {
			t.Errorf("errorText(%q) = %q, want %q", in, got, want)
		}
	}
	if got := errorText("ssh: handshake failed: ssh: unable to authenticate"); !strings.HasPrefix(got, "NEED_PASSWORD: credenziali rifiutate") {
		t.Errorf("ssh auth: %q", got)
	}
}

// RevealLocal says a file is gone instead of failing with "exit status 1".
func TestRevealLocalMissing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "gone.txt")
	err := NewApp().RevealLocal(p)
	if err == nil || !strings.Contains(err.Error(), p) {
		t.Fatalf("got %v", err)
	}
}
