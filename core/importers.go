package core

import (
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"howett.net/plist"
)

// Imported is a site found in another client, with its password if readable.
type Imported struct {
	Site     Site
	Password string
	// LegacyKeys are the ImportedFrom values earlier versions gave the same
	// site: a site saved with one of them is updated (and gets the new key)
	// instead of being imported again beside it.
	LegacyKeys []string
}

type ImportResult struct {
	Source        string   `json:"source"`
	Added         int      `json:"added"`
	Updated       int      `json:"updated"`
	Skipped       []string `json:"skipped,omitempty"`
	WithPassword  int      `json:"withPassword"`
	MissingSecret int      `json:"missingPassword"`
}

func DefaultFileZillaPath() string {
	return filepath.Join(os.Getenv("HOME"), ".config", "filezilla", "sitemanager.xml")
}

func DefaultTransmitPath() string {
	return filepath.Join(os.Getenv("HOME"), "Library", "Application Support", "Transmit", "Connections.transmitstore")
}

// ---------------- FileZilla ----------------

type fzServer struct {
	Host     string `xml:"Host"`
	Port     int    `xml:"Port"`
	Protocol int    `xml:"Protocol"`
	User     string `xml:"User"`
	Pass     struct {
		Encoding string `xml:"encoding,attr"`
		Value    string `xml:",chardata"`
	} `xml:"Pass"`
	Logontype int    `xml:"Logontype"`
	Keyfile   string `xml:"Keyfile"`
	PasvMode  string `xml:"PasvMode"`
	Name      string `xml:"Name"`
	Comments  string `xml:"Comments"`
	LocalDir  string `xml:"LocalDir"`
	RemoteDir string `xml:"RemoteDir"`
}

func ParseFileZilla(file string, prefix string) ([]Imported, []string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	dec := xml.NewDecoder(f)
	var stack []string // folder names
	var pending []bool // folder name not yet read
	var out []Imported
	var skipped []string
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "Folder":
				stack = append(stack, "")
				pending = append(pending, true)
			case "Server":
				var s fzServer
				if err := dec.DecodeElement(&s, &t); err != nil {
					return nil, nil, err
				}
				// the site is recognised by where it is in FileZilla
				// (fzToSite's ImportedFrom), not by where the import puts
				// it: the app imports under "FileZilla", the CLI under
				// --folder or at the top
				fzFolder := CleanFolder(strings.Join(stack, "/"))
				folder := CleanFolder(prefix + "/" + fzFolder)
				im, ok := fzToSite(s, fzFolder)
				if !ok {
					skipped = append(skipped, folder+"/"+s.Name+" (unsupported protocol)")
					continue
				}
				im.Site.Folder = folder
				// earlier versions keyed it on the folder with the prefix
				for _, p := range []string{prefix, "FileZilla"} {
					old := Site{Folder: CleanFolder(p + "/" + fzFolder), Name: im.Site.Name}
					if k := "filezilla:" + old.FullPath(); k != im.Site.ImportedFrom && !slices.Contains(im.LegacyKeys, k) {
						im.LegacyKeys = append(im.LegacyKeys, k)
					}
				}
				out = append(out, im)
			}
		case xml.CharData:
			if n := len(stack); n > 0 && pending[n-1] {
				if name := strings.TrimSpace(string(t)); name != "" {
					stack[n-1] = strings.ReplaceAll(name, "/", "-")
					pending[n-1] = false
				}
			}
		case xml.EndElement:
			if t.Name.Local == "Folder" && len(stack) > 0 {
				stack = stack[:len(stack)-1]
				pending = pending[:len(pending)-1]
			}
		}
	}
	return out, skipped, nil
}

func fzToSite(s fzServer, folder string) (Imported, bool) {
	site := Site{
		Name:       s.Name,
		Folder:     folder,
		Host:       s.Host,
		Port:       s.Port,
		User:       s.User,
		Auth:       AuthPassword,
		Notes:      s.Comments,
		LocalPath:  s.LocalDir,
		RemotePath: fzRemoteDir(s.RemoteDir),
	}
	if site.Name == "" {
		site.Name = s.Host
	}
	switch s.Protocol {
	case 0: // "use explicit FTP over TLS if available", FileZilla's default
		site.Protocol = ProtoFTPS // never fall back to sending the password in clear
	case 6: // "only use plain FTP (insecure)"
		site.Protocol = ProtoFTP
	case 1:
		site.Protocol = ProtoSFTP
	case 3:
		site.Protocol = ProtoFTPSImplicit
	case 4:
		site.Protocol = ProtoFTPS
	default:
		return Imported{}, false
	}
	switch s.Logontype {
	case 0:
		site.Auth = AuthAnonymous
	case 2, 3:
		site.Auth = AuthAsk
	case 5:
		site.Auth = AuthKey
		site.KeyFile = s.Keyfile
	}
	pass := ""
	if s.Pass.Encoding == "base64" {
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s.Pass.Value)); err == nil {
			pass = string(b)
		}
	} else if s.Pass.Encoding == "" {
		pass = s.Pass.Value
	}
	// folder is where the site is in FileZilla's Site Manager, so this is
	// the same whatever folder the import puts it in
	site.ImportedFrom = "filezilla:" + site.FullPath()
	return Imported{Site: site, Password: pass}, true
}

// fzRemoteDir decodes FileZilla's "1 0 4 home 3 www" path format.
func fzRemoteDir(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// type SP prefixLen [SP prefix] then (len SP segment)*
	rest := s
	next := func() (int, bool) {
		rest = strings.TrimLeft(rest, " ")
		i := strings.IndexByte(rest, ' ')
		if i < 0 {
			i = len(rest)
		}
		n, err := strconv.Atoi(rest[:i])
		if err != nil {
			return 0, false
		}
		rest = rest[i:]
		return n, true
	}
	if _, ok := next(); !ok { // server type
		return ""
	}
	pl, ok := next()
	if !ok {
		return ""
	}
	// lengths count characters, not bytes ("città" is 5)
	take := func(n int) (string, bool) {
		i := 0
		for range n {
			if i >= len(rest) {
				return "", false
			}
			_, size := utf8.DecodeRuneInString(rest[i:])
			i += size
		}
		seg := rest[:i]
		rest = rest[i:]
		return seg, true
	}
	if pl > 0 {
		rest = strings.TrimPrefix(rest, " ")
		if _, ok := take(pl); !ok {
			return ""
		}
	}
	segs := []string{}
	for strings.TrimSpace(rest) != "" {
		n, ok := next()
		if !ok {
			break
		}
		rest = strings.TrimPrefix(rest, " ")
		seg, ok := take(n)
		if !ok {
			break
		}
		segs = append(segs, seg)
	}
	return "/" + strings.Join(segs, "/")
}

// ---------------- Transmit 5 ----------------

func fourCC(v interface{}) string {
	var n uint64
	switch x := v.(type) {
	case uint64:
		n = x
	case int64:
		n = uint64(x)
	default:
		return ""
	}
	return strings.TrimSpace(string([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}))
}

func ParseTransmit(file string, prefix string) ([]Imported, []string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, err
	}
	var root map[string]interface{}
	if _, err := plist.Unmarshal(data, &root); err != nil {
		return nil, nil, err
	}
	objs, _ := root["$objects"].([]interface{})
	deref := func(v interface{}) interface{} {
		if u, ok := v.(plist.UID); ok && int(u) < len(objs) {
			return objs[u]
		}
		return v
	}
	str := func(o map[string]interface{}, k string) string {
		s, _ := deref(o[k]).(string)
		if s == "$null" {
			return ""
		}
		return s
	}
	className := func(o map[string]interface{}) string {
		c, _ := deref(o["$class"]).(map[string]interface{})
		n, _ := c["$classname"].(string)
		return n
	}
	var folderOf func(v interface{}, depth int) string
	folderOf = func(v interface{}, depth int) string {
		g, ok := deref(v).(map[string]interface{})
		if !ok || depth > 20 || className(g) != "TRConnectionGroup" {
			return ""
		}
		name := str(g, "name")
		parent := folderOf(g["parent"], depth+1)
		if name == "GlobalSiteGroup" || name == "" {
			return parent
		}
		return CleanFolder(parent + "/" + strings.ReplaceAll(name, "/", "-"))
	}
	var out []Imported
	var skipped []string
	for _, o := range objs {
		m, ok := o.(map[string]interface{})
		if !ok || className(m) != "TRConnectionItem" {
			continue
		}
		name := str(m, "name")
		proto := fourCC(deref(m["protocol"]))
		site := Site{
			Name:       name,
			Folder:     CleanFolder(prefix + "/" + folderOf(m["parent"], 0)),
			Host:       str(m, "address"),
			User:       str(m, "username"),
			RemotePath: str(m, "remotePath"),
			LocalPath:  str(m, "localPath"),
			Auth:       AuthPassword,
		}
		if p, ok := deref(m["port"]).(uint64); ok {
			site.Port = int(p)
		}
		switch proto {
		case "FTP":
			site.Protocol = ProtoFTP
		case "FTPS":
			site.Protocol = ProtoFTPS
		case "SFTP":
			site.Protocol = ProtoSFTP
			if k, ok := deref(m["privateKey"]).(map[string]interface{}); ok && k != nil {
				site.Auth = AuthAgent
			}
		default:
			skipped = append(skipped, fmt.Sprintf("%s (protocol %s not supported)", name, proto))
			continue
		}
		if site.Name == "" {
			site.Name = site.Host
		}
		// the key is Transmit's own id, independent of the folder the import
		// uses; without one the site is not matched on a re-import (an empty
		// id shared by several sites would merge them into one)
		if id := str(m, "identifier"); id != "" {
			site.ImportedFrom = "transmit:" + id
		}
		out = append(out, Imported{Site: site})
	}
	return out, skipped, nil
}

// keepLocalChoices carries over to a re-imported site what was decided in
// FTPort: permissions, trust, where it sits and its local folder (copies of
// edited files go there), and the fields the other client left empty.
func keepLocalChoices(ex Site, s *Site) {
	// what was made safer here stays: the other client's plain FTP does not
	// replace FTPS or SFTP, and its password does not replace a key, the
	// agent or "ask every time"
	if s.Protocol == ProtoFTP && ex.Protocol != ProtoFTP {
		s.Protocol, s.Port = ex.Protocol, ex.Port
	}
	if ex.Auth == AuthKey || ex.Auth == AuthAgent || ex.Auth == AuthAsk {
		s.Auth = ex.Auth
	}
	s.ReadOnly, s.NoDelete, s.InsecureTLS, s.DisableEPSV = ex.ReadOnly, ex.NoDelete, ex.InsecureTLS, ex.DisableEPSV
	s.TrustedCert, s.TrustedHostKey, s.BackupAsked, s.NoHistory = ex.TrustedCert, ex.TrustedHostKey, ex.BackupAsked, ex.NoHistory
	s.Name, s.Folder = ex.Name, ex.Folder
	if ex.LocalPath != "" {
		s.LocalPath = ex.LocalPath
	}
	if s.RemotePath == "" {
		s.RemotePath = ex.RemotePath
	}
	if s.Notes == "" {
		s.Notes = ex.Notes
	}
	if s.KeyFile == "" {
		s.KeyFile = ex.KeyFile
	}
}

// ApplyImport merges imported sites into the store; re-importing updates
// existing entries instead of duplicating them. check, when set, may refuse
// the update of an existing site (the CLI applies its own limits with it);
// refused sites are listed as skipped. A site that now points to another
// host loses its saved password unless the import brings a new one: the old
// password belongs to the old server.
func ApplyImport(source string, items []Imported, skipped []string, check func(old, updated Site) error) (ImportResult, error) {
	res := ImportResult{Source: source, Skipped: skipped}
	type pw struct{ id, pass string }
	var pws []pw
	var drop []string
	err := Update(func(st *Store) error {
		// by id, not by pointer: Upsert may grow st.Sites and move them
		byKey := map[string]string{}
		for _, s := range st.Sites {
			if s.ImportedFrom != "" {
				byKey[s.ImportedFrom] = s.ID
			}
		}
		for _, im := range items {
			s := im.Site
			var ex *Site
			id, ok := byKey[s.ImportedFrom]
			if !ok && s.ImportedFrom != "" {
				for _, k := range im.LegacyKeys {
					if id, ok = byKey[k]; ok {
						// the site gets the new key: no other item claims
						// it with the old one
						delete(byKey, k)
						break
					}
				}
			}
			if ok {
				ex, _ = st.Find(id)
			}
			if ex != nil {
				s.ID = ex.ID
				keepLocalChoices(*ex, &s)
				if check != nil {
					if err := check(*ex, s); err != nil {
						res.Skipped = append(res.Skipped, s.FullPath()+": "+err.Error())
						continue
					}
				}
				if !strings.EqualFold(ex.Host, s.Host) && im.Password == "" {
					drop = append(drop, ex.ID)
				}
				res.Updated++
			} else {
				res.Added++
			}
			saved := st.Upsert(s)
			if s.ImportedFrom != "" {
				byKey[s.ImportedFrom] = saved.ID // the same site twice in the file updates it
			}
			switch {
			case saved.Auth == AuthAsk:
				drop = append(drop, saved.ID) // nothing stays saved
			case saved.Auth == AuthKey && saved.KeyFile != "":
				// the Keychain holds the key's passphrase (dialSFTP): the
				// other client's login password would take its place
			case im.Password != "":
				pws = append(pws, pw{saved.ID, im.Password})
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	for _, id := range drop {
		DeletePassword(id)
	}
	for _, p := range pws {
		if err := SetPassword(p.id, p.pass); err == nil {
			res.WithPassword++
		}
	}
	res.MissingSecret = res.Added + res.Updated - res.WithPassword
	return res, nil
}
