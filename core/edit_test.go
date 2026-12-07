package core

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Needs the test SFTP server: FTPORT_TEST_SITE=<site ref> FTPORT_TEST_FILE=<remote path>
func TestEditUploadsOnSave(t *testing.T) {
	site, file := os.Getenv("FTPORT_TEST_SITE"), os.Getenv("FTPORT_TEST_FILE")
	if site == "" {
		t.Skip("no test server")
	}
	ed, _ := NewEditor()
	ed.Launch = func(string) error { return nil }
	s, err := ed.Open(site, file)
	if err != nil {
		t.Fatal(err)
	}
	// atomic save like VS Code / vim: write temp then rename
	tmp := filepath.Join(filepath.Dir(s.Local), ".tmp-save")
	os.WriteFile(tmp, []byte("modificato\n"), 0o600)
	os.Rename(tmp, s.Local)
	time.Sleep(1500 * time.Millisecond)
	_, c, err := ed.connect(site)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var b bytes.Buffer
	c.Retrieve(file, &b)
	if b.String() != "modificato\n" {
		t.Fatalf("remote = %q", b.String())
	}
	// in-place save
	os.WriteFile(s.Local, []byte("seconda\n"), 0o600)
	time.Sleep(1500 * time.Millisecond)
	b.Reset()
	c.Retrieve(file, &b)
	if b.String() != "seconda\n" || ed.Sessions()[0].Uploads != 2 {
		t.Fatalf("remote = %q uploads=%d", b.String(), ed.Sessions()[0].Uploads)
	}
	ed.Close(s.ID)
}
