package ad

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net"
	"strings"
	"time"

	"logd/internal/ldap"
	"logd/internal/say"
)

// Certificate describes the certificate of a controller, so that people can decide whether they trust it.
type Certificate struct {
	Names  []string `json:"names"`
	Issuer string   `json:"issuer"`
	Until  int64    `json:"until"` // unix ms
	Print  string   `json:"print"` // SHA-256
	Good   bool     `json:"good"`  // it is trusted
	Helps  bool     `json:"helps"` // to trust it would help: the name and the time are right
	PEM    string   `json:"pem"`

	// The certificate of the CA that has signed it, if it is known. To trust the CA is better: it lasts longer, and all controllers
	// usually have certificates of the same one.
	CA      string `json:"ca"` // PEM
	CAUntil int64  `json:"ca_until"`

	leaf *x509.Certificate
}

// tls prepares the encryption for one controller. The probe gets the certificate also if it is not trusted.
func (s *Settings) tls(host string, p *Probe) (*tls.Config, error) {
	pool, err := s.roots()
	if err != nil {
		return nil, err
	}
	conf := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}
	conf.VerifyConnection = func(t tls.ConnectionState) error { // checks the same as usual, but shows the certificate first
		leaf := t.PeerCertificates[0]
		var err error
		if !s.Trust {
			o := x509.VerifyOptions{Roots: pool, DNSName: host, Intermediates: x509.NewCertPool()}
			for _, c := range t.PeerCertificates[1:] {
				o.Intermediates.AddCert(c)
			}
			_, err = leaf.Verify(o)
		}
		if p != nil {
			p.Cert = describe(leaf)
			now := time.Now()
			p.Cert.Good = err == nil && !s.Trust
			p.Cert.Helps = leaf.VerifyHostname(host) == nil && now.After(leaf.NotBefore) && now.Before(leaf.NotAfter)
			for _, c := range t.PeerCertificates[1:] {
				p.Cert.signedBy(c)
			}
		}
		if err != nil {
			return untrusted{err, leaf}
		}
		return nil
	}
	return conf, nil
}

func describe(c *x509.Certificate) *Certificate {
	h := sha256.Sum256(c.Raw)
	out := &Certificate{Names: c.DNSNames, Issuer: c.Issuer.CommonName, Until: c.NotAfter.UnixMilli(), Print: strings.ToUpper(hex.EncodeToString(h[:])), PEM: text(c), leaf: c}
	if len(out.Names) == 0 {
		out.Names = []string{c.Subject.CommonName}
	}
	if out.Issuer == "" {
		out.Issuer = c.Issuer.String()
	}
	return out
}

func text(c *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
}

// signedBy remembers the CA if it is the one that has signed this certificate.
func (c *Certificate) signedBy(ca *x509.Certificate) {
	if ca.IsCA && !ca.Equal(c.leaf) && ca.NotAfter.UnixMilli() > c.CAUntil && c.leaf.CheckSignatureFrom(ca) == nil {
		c.CA, c.CAUntil = text(ca), ca.NotAfter.UnixMilli()
	}
}

// signers looks for the CAs in the domain: a CA that belongs to the domain is published there.
func (l *login) signers(servers []*Probe) error {
	need := false
	for _, p := range servers {
		need = need || p.Cert != nil && p.Cert.CA == ""
	}
	if !need {
		return nil
	}
	list, err := l.Search("CN=Public Key Services,CN=Services,"+l.config, ldap.Tree, ldap.Is("objectClass", "certificationAuthority"), 200, "cACertificate")
	var e *ldap.Error
	if errors.As(err, &e) { // the domain has no CA
		return nil
	}
	if err != nil {
		return l.failed(err)
	}
	for i := range list {
		for _, b := range list[i].Values["cACertificate"] {
			if ca, err := x509.ParseCertificate(b); err == nil {
				for _, p := range servers {
					if p.Cert != nil {
						p.Cert.signedBy(ca)
					}
				}
			}
		}
	}
	return nil
}

/* ---------- errors in words that help ---------- */

type untrusted struct {
	error
	cert *x509.Certificate
}

func (u untrusted) Unwrap() error { return u.error }

func explain(server string, err error) error {
	var u untrusted
	if errors.As(err, &u) {
		c := describe(u.cert)
		var name x509.HostnameError
		var unknown x509.UnknownAuthorityError
		var invalid x509.CertificateInvalidError
		switch {
		case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
			return say.T("The certificate of {0} is not valid now, only from {1} to {2}", server, u.cert.NotBefore.Format("2006-01-02"), u.cert.NotAfter.Format("2006-01-02"))
		case errors.As(err, &unknown):
			return say.T("The certificate of {0} is not trusted here. It was signed by {1}.", server, c.Issuer)
		case errors.As(err, &name) && len(u.cert.DNSNames) > 0:
			return say.T("The certificate of {0} is for another name: {1}. Write that name in the settings.", server, strings.Join(c.Names, ", "))
		}
		return say.T("The certificate of {0} cannot be used: {1}", server, u.error.Error())
	}
	var e *ldap.Error
	if errors.As(err, &e) {
		if e.Code == ldap.StrongerAuth || e.Code == ldap.Confidential {
			return say.T("{0} takes passwords only with encryption. Choose TLS or STARTTLS.", server)
		}
		return say.T("{0} answered: {1}", server, e.Error())
	}
	var t say.Text
	if errors.As(err, &t) {
		return t
	}
	if errors.Is(err, ldap.ErrNoTLS) {
		return say.T("{0} does not begin the encryption. Most likely it has no certificate, or the port is wrong.", server)
	}
	var d *net.DNSError
	if errors.As(err, &d) && d.IsNotFound {
		return say.T("DNS does not know the name {0}", server)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || isTimeout(err) {
		return say.T("{0} did not answer in time", server)
	}
	return say.T("{0} cannot be reached: {1}", server, err.Error())
}

func isTimeout(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// refused reads why the domain does not let somebody in. Except for a locked account it says so only if the password was right.
func refused(text string) error {
	_, code, _ := strings.Cut(text, ", data ")
	code, _, _ = strings.Cut(code, ",")
	switch strings.TrimSpace(code) {
	case "530":
		return say.T("The domain does not allow this account to log in at this time")
	case "531":
		return say.T("The domain does not allow this account to log in from here")
	case "532", "773":
		return say.T("The password has expired. Change it in Windows first.")
	case "533":
		return say.T("This account is disabled in the domain")
	case "701":
		return say.T("This account has expired in the domain")
	case "775":
		return say.T("This account is locked in the domain. Try again later, or ask an administrator of the domain.")
	}
	return Wrong
}
