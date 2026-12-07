package core

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// CertInfo describes a server certificate the system does not trust.
type CertInfo struct {
	Host        string    `json:"host"`
	Fingerprint string    `json:"fingerprint"` // sha256 of the leaf, hex
	Subject     string    `json:"subject"`
	Issuer      string    `json:"issuer"`
	Names       []string  `json:"names"`
	NotBefore   time.Time `json:"notBefore"`
	NotAfter    time.Time `json:"notAfter"`
	Reason      string    `json:"reason"`
}

// CertError is returned when the certificate is not trusted by macOS and
// was not accepted by the user for this site.
type CertError struct{ Info CertInfo }

func (e *CertError) Error() string {
	b, _ := json.Marshal(e.Info)
	return "CERT_UNTRUSTED:" + string(b)
}

const CertHint = "the server certificate is not trusted: open the site in the FTPort app to review and accept it"

func Fingerprint(der []byte) string {
	h := sha256.Sum256(der)
	return hex.EncodeToString(h[:])
}

// tlsConfig verifies normally, then falls back to the fingerprint the user
// accepted for this site (shared hostings often present a certificate for
// another name).
func tlsConfig(s *Site) *tls.Config {
	return &tls.Config{
		ServerName:         s.Host,
		InsecureSkipVerify: true, // verification is done below
		// TLS 1.3 breaks uploads on several FTP servers (Pure-FTPd among
		// them): the server sends a session ticket on the data connection,
		// the uploading client never reads it, and closing the socket with
		// unread data sends a reset → "451 Error during read from data
		// connection". TLS 1.2 avoids it.
		MaxVersion:         tls.VersionTLS12,
		ClientSessionCache: tls.NewLRUClientSessionCache(32),
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if s.InsecureTLS || len(raw) == 0 {
				return nil
			}
			certs := make([]*x509.Certificate, 0, len(raw))
			for _, r := range raw {
				c, err := x509.ParseCertificate(r)
				if err != nil {
					return err
				}
				certs = append(certs, c)
			}
			leaf := certs[0]
			inter := x509.NewCertPool()
			for _, c := range certs[1:] {
				inter.AddCert(c)
			}
			_, verr := leaf.Verify(x509.VerifyOptions{DNSName: s.Host, Intermediates: inter})
			if verr == nil {
				return nil
			}
			fp := Fingerprint(raw[0])
			if s.TrustedCert != "" && strings.EqualFold(s.TrustedCert, fp) {
				return nil
			}
			reason := verr.Error()
			var hn x509.HostnameError
			if errors.As(verr, &hn) {
				reason = "il certificato è intestato a un altro nome"
			}
			var ua x509.UnknownAuthorityError
			if errors.As(verr, &ua) {
				reason = "certificato autofirmato o di un'autorità sconosciuta"
			}
			var ci x509.CertificateInvalidError
			if errors.As(verr, &ci) && ci.Reason == x509.Expired {
				reason = "certificato scaduto"
			}
			if s.TrustedCert != "" {
				reason = "ATTENZIONE: il certificato è cambiato rispetto a quello accettato. " + reason
			}
			return &CertError{CertInfo{
				Host: s.Host, Fingerprint: fp, Subject: leaf.Subject.CommonName, Issuer: leaf.Issuer.CommonName,
				Names: leaf.DNSNames, NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter, Reason: reason,
			}}
		},
	}
}
