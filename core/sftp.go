package core

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

type sftpClient struct {
	ssh  *ssh.Client
	c    *sftp.Client
	home string
}

func knownHostsFile() string { return filepath.Join(DataDir(), "known_hosts") }

// hostKeyCallback trusts a host on first use and rejects changed keys.
func hostKeyCallback() ssh.HostKeyCallback {
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		f := knownHostsFile()
		files := []string{}
		for _, p := range []string{f, filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")} {
			if _, err := os.Stat(p); err == nil {
				files = append(files, p)
			}
		}
		if len(files) > 0 {
			cb, err := knownhosts.New(files...)
			if err == nil {
				err = cb(host, remote, key)
				if err == nil {
					return nil
				}
				var ke *knownhosts.KeyError
				if errors.As(err, &ke) && len(ke.Want) > 0 {
					return fmt.Errorf("HOST KEY CHANGED for %s: refusing to connect (remove the old line from %s if this is expected)", host, f)
				}
			}
		}
		os.MkdirAll(filepath.Dir(f), 0o700)
		fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer fh.Close()
		_, err = fh.WriteString(knownhosts.Line([]string{knownhosts.Normalize(host)}, key) + "\n")
		return err
	}
}

func dialSFTP(s *Site, pass string) (Client, error) {
	port := s.Port
	if port == 0 {
		port = 22
	}
	var auths []ssh.AuthMethod
	if s.KeyFile != "" {
		kf := expandHome(s.KeyFile)
		data, err := os.ReadFile(kf)
		if err != nil {
			return nil, fmt.Errorf("reading key file: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(data)
		var pm *ssh.PassphraseMissingError
		if errors.As(err, &pm) {
			pp, _ := GetPassword(s.ID + ".passphrase")
			if pp == "" {
				pp = pass
			}
			signer, err = ssh.ParsePrivateKeyWithPassphrase(data, []byte(pp))
		}
		if err != nil {
			return nil, fmt.Errorf("parsing key file: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" && (s.Auth == AuthAgent || s.Auth == AuthKey) {
		if conn, err := net.Dial("unix", sock); err == nil {
			auths = append(auths, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
		}
	}
	if pass != "" {
		auths = append(auths, ssh.Password(pass),
			ssh.KeyboardInteractive(func(user, instr string, qs []string, echos []bool) ([]string, error) {
				ans := make([]string, len(qs))
				for i := range qs {
					ans[i] = pass
				}
				return ans, nil
			}))
	}
	cfg := &ssh.ClientConfig{
		User:            s.User,
		Auth:            auths,
		HostKeyCallback: hostKeyCallback(),
		Timeout:         20 * time.Second,
	}
	sc, err := ssh.Dial("tcp", net.JoinHostPort(s.Host, strconv.Itoa(port)), cfg)
	if err != nil {
		return nil, err
	}
	c, err := sftp.NewClient(sc, sftp.UseConcurrentWrites(true))
	if err != nil {
		sc.Close()
		return nil, err
	}
	home, _ := c.Getwd()
	if home == "" {
		home = "/"
	}
	return &sftpClient{ssh: sc, c: c, home: home}, nil
}

func fiToEntry(dir string, fi os.FileInfo) Entry {
	return Entry{
		Name:    fi.Name(),
		Path:    path.Join(dir, fi.Name()),
		IsDir:   fi.IsDir(),
		IsLink:  fi.Mode()&os.ModeSymlink != 0,
		Size:    fi.Size(),
		ModTime: fi.ModTime(),
		Mode:    fi.Mode().Perm().String(),
	}
}

func (c *sftpClient) Home() string { return c.home }

func (c *sftpClient) List(dir string) ([]Entry, error) {
	fis, err := c.c.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(fis))
	for _, fi := range fis {
		e := fiToEntry(dir, fi)
		if e.IsLink {
			if st, err := c.c.Stat(e.Path); err == nil && st.IsDir() {
				e.IsDir = true
			}
		}
		out = append(out, e)
	}
	sortEntries(out)
	return out, nil
}

func (c *sftpClient) Stat(p string) (Entry, error) {
	fi, err := c.c.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return Entry{}, fmt.Errorf("%s: %w", p, ErrNotFound)
		}
		return Entry{}, err
	}
	e := fiToEntry(path.Dir(p), fi)
	e.Path = path.Clean(p)
	return e, nil
}

func (c *sftpClient) Retrieve(p string, w io.Writer) error {
	f, err := c.c.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteTo(w)
	return err
}

func (c *sftpClient) Store(p string, r io.Reader) error {
	f, err := c.c.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	_, err = f.ReadFrom(r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (c *sftpClient) Mkdir(p string) error     { return c.c.Mkdir(p) }
func (c *sftpClient) Remove(p string) error    { return c.c.Remove(p) }
func (c *sftpClient) RemoveDir(p string) error { return c.c.RemoveDirectory(p) }
func (c *sftpClient) Rename(a, b string) error {
	if err := c.c.PosixRename(a, b); err != nil {
		return c.c.Rename(a, b)
	}
	return nil
}
func (c *sftpClient) Replace(tmp, target string) error {
	if err := c.c.PosixRename(tmp, target); err == nil {
		return nil
	}
	if err := c.c.Rename(tmp, target); err == nil {
		return nil
	}
	c.c.Remove(target)
	return c.c.Rename(tmp, target)
}

func (c *sftpClient) SetModTime(p string, t time.Time) error { return c.c.Chtimes(p, t, t) }

func (c *sftpClient) Chmod(p string, m uint32) error { return c.c.Chmod(p, os.FileMode(m)) }
func (c *sftpClient) Close() error {
	c.c.Close()
	return c.ssh.Close()
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(os.Getenv("HOME"), p[2:])
	}
	return p
}
