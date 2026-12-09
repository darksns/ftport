package core

import "testing"

// A remote path typed relative to the login folder becomes absolute on the
// first connection, in the saved site too.
func TestAbsoluteRemotePath(t *testing.T) {
	var id string
	if err := Update(func(st *Store) error {
		id = st.Upsert(Site{Name: "rel", Host: "h.example", Protocol: ProtoSFTP, RemotePath: "public_html"}).ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, _ := LoadStore()
	s, _ := st.Find(id)
	absoluteRemotePath(s, "/home/u")
	if s.RemotePath != "/home/u/public_html" {
		t.Fatalf("in memory: %q", s.RemotePath)
	}
	st, _ = LoadStore()
	if x, _ := st.Find(id); x.RemotePath != "/home/u/public_html" {
		t.Fatalf("saved: %q", x.RemotePath)
	}
	for _, c := range []struct{ rp, home, want string }{
		{"/var/www", "/home/u", "/var/www"},
		{"", "/home/u", ""},
		{"www", "", "www"}, // no usable home: left as it is
		{"../shared/www", "/home/u", "/home/shared/www"},
	} {
		s := &Site{RemotePath: c.rp}
		absoluteRemotePath(s, c.home)
		if s.RemotePath != c.want {
			t.Errorf("%q in %q = %q", c.rp, c.home, s.RemotePath)
		}
	}
}
