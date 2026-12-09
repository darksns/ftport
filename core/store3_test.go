package core

import (
	"errors"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

// Two sites with the same "Folder/Name" are ambiguous, not the first one.
func TestFindDuplicateFullPath(t *testing.T) {
	st := &Store{Sites: []Site{
		{ID: "1", Name: "Shop", Folder: "Clienti", Host: "prod"},
		{ID: "2", Name: "Shop", Folder: "Clienti", Host: "staging"},
		{ID: "3", Name: "Blog", Folder: "Clienti"},
		{ID: "4", Name: "Blog", Folder: "Archivio"},
	}}
	if s, err := st.Find("Clienti/Shop"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("duplicate full path: %+v %v", s, err)
	}
	if s, err := st.Find("2"); err != nil || s.Host != "staging" {
		t.Errorf("by id: %+v %v", s, err)
	}
	if s, err := st.Find("clienti/blog"); err != nil || s.ID != "3" {
		t.Errorf("full path over name: %+v %v", s, err)
	}
}

// FileZilla counts the lengths in its paths in characters.
func TestFzRemoteDirUnicode(t *testing.T) {
	for in, want := range map[string]string{
		"1 0 5 città 3 www": "/città/www",
		"1 0 2 è 3 a b 1 ü": "",
		"1 0 4 perù":        "/perù",
	} {
		got := fzRemoteDir(in)
		if want == "" {
			continue // malformed: anything but a panic
		}
		if got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// "Ask every time" does not use a password left in the Keychain, and a
// re-import keeps what was made safer in FTPort.
func TestAskAndReimport(t *testing.T) {
	keyring.MockInit()
	t.Setenv("FTPORT_HOME", t.TempDir())
	SetPassword("ask1", "old")
	if _, err := Connect(&Site{ID: "ask1", Protocol: ProtoFTP, Host: "127.0.0.1", Port: 1, Auth: AuthAsk}, ""); !errors.Is(err, ErrNeedsSecret) {
		t.Errorf("ask site connected with the stored password: %v", err)
	}

	first := []Imported{
		{Site: Site{Name: "a", Host: "a.example", Protocol: ProtoFTP, ImportedFrom: "transmit:a"}, Password: "pa"},
		{Site: Site{Name: "b", Host: "b.example", Protocol: ProtoFTP, ImportedFrom: "transmit:b"}, Password: "pb"},
	}
	if _, err := ApplyImport("transmit", first, nil, nil); err != nil {
		t.Fatal(err)
	}
	Update(func(st *Store) error {
		a, _ := st.Find("a")
		a.Protocol = ProtoFTPS
		b, _ := st.Find("b")
		b.Auth = AuthAsk
		return nil
	})
	st, _ := LoadStore()
	b, _ := st.Find("b")
	DeletePassword(b.ID) // as SaveSite does
	if _, err := ApplyImport("transmit", first, nil, nil); err != nil {
		t.Fatal(err)
	}
	st, _ = LoadStore()
	a, _ := st.Find("a")
	b, _ = st.Find("b")
	if a.Protocol != ProtoFTPS {
		t.Errorf("re-import went back to plain FTP")
	}
	if b.Auth != AuthAsk || HasPassword(b.ID) {
		t.Errorf("ask site: auth %s, password saved %v", b.Auth, HasPassword(b.ID))
	}
}
