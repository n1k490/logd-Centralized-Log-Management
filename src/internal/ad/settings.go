// Package ad lets people log in with their name and password in Active Directory. Their groups there decide what they may do here.
//
// It needs no account of its own in the domain: the person's own login is used to ask the domain controller who this is and which
// groups he has, also those that he has through other groups. The password goes to the domain controller and is not kept.
package ad

import (
	"crypto/x509"
	"encoding/pem"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"logd/internal/ldap"
	"logd/internal/say"
)

// Settings say which domain it is and who may come in.
type Settings struct {
	On       bool     `json:"on"`
	Domain   string   `json:"domain"`   // corp.example.ge
	Servers  []string `json:"servers"`  // domain controllers; empty: found through DNS
	Security string   `json:"security"` // tls, starttls or none
	CA       string   `json:"ca"`       // certificates (PEM) that are trusted; empty: those of the system
	Trust    bool     `json:"trust"`    // any certificate is good
	Groups   []Group  `json:"groups"`
	Hours    int      `json:"hours"` // after so many hours people have to log in again
}

// Group gives a role to everybody who is in a group of the domain.
type Group struct {
	Name string `json:"name"` // as in Active Directory; also a DN or a SID
	Role string `json:"role"`
}

func Default() Settings {
	return Settings{Security: ldap.TLS, Servers: []string{}, Groups: []Group{}, Hours: 12}
}

// Clone returns a copy that shares nothing.
func (s Settings) Clone() Settings {
	s.Servers, s.Groups = slices.Clone(s.Servers), slices.Clone(s.Groups)
	return s
}

// Role returns the highest role of the given groups, or nothing.
func (s *Settings) Role(groups []string) string {
	best := ""
	for _, g := range s.Groups {
		if slices.ContainsFunc(groups, func(x string) bool { return strings.EqualFold(x, g.Name) }) && rank[g.Role] > rank[best] {
			best = g.Role
		}
	}
	return best
}

// Lasts is how long a login is good for.
func (s *Settings) Lasts() time.Duration { return time.Duration(s.Hours) * time.Hour }

var rank = map[string]int{"viewer": 1, "editor": 2, "admin": 3}

const maxHours = 30 * 24

var (
	domainName = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	sidText    = regexp.MustCompile(`^S-1-[0-9]+(-[0-9]+)+$`)
)

// Check finds mistakes before settings are saved or tried.
func (s *Settings) Check() error {
	s.Domain = strings.ToLower(strings.Trim(strings.TrimSpace(s.Domain), "."))
	if s.Security != ldap.TLS && s.Security != ldap.StartTLS && s.Security != ldap.None {
		return say.T("The security must be starttls, tls or none")
	}
	if s.Hours < 1 || s.Hours > maxHours {
		return say.T("A login can last 1 hour to {0} days", maxHours/24)
	}
	if len(s.Servers) > 20 || len(s.Groups) > 200 || len(s.CA) > 200_000 {
		return say.T("The text is too long")
	}
	if s.Domain != "" && !domainName.MatchString(s.Domain) {
		return say.T("Write the full name of the domain, like corp.example.ge")
	}
	for _, x := range s.Servers {
		if _, _, err := s.address(x); err != nil {
			return err
		}
	}
	if strings.TrimSpace(s.CA) != "" {
		if _, err := s.roots(); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for i := range s.Groups {
		g := &s.Groups[i]
		g.Name = strings.TrimSpace(g.Name)
		if g.Name == "" || utf8.RuneCountInString(g.Name) > 300 || strings.ContainsFunc(g.Name, unicode.IsControl) {
			return say.T("A group needs a name, as it is in Active Directory")
		}
		if rank[g.Role] == 0 {
			return say.T("The role must be admin, editor or viewer")
		}
		if k := strings.ToLower(g.Name); seen[k] {
			return say.T("The group {0} is there twice", g.Name)
		} else {
			seen[k] = true
		}
	}
	if !s.On {
		return nil
	}
	if s.Domain == "" {
		return say.T("Write the full name of the domain, like corp.example.ge")
	}
	if len(s.Groups) == 0 {
		return say.T("Add at least one group, otherwise nobody can log in with the domain")
	}
	return nil
}

// address splits what people write for a domain controller: a name, perhaps with a port.
func (s *Settings) address(text string) (host, port string, err error) {
	host, port, e := net.SplitHostPort(text)
	if e != nil {
		host, port = strings.Trim(text, "[]"), map[bool]string{true: "636", false: "389"}[s.Security == ldap.TLS]
	}
	if n, e := strconv.Atoi(port); e != nil || n < 1 || n > 65535 || net.ParseIP(host) == nil && !domainName.MatchString(host) && !regexp.MustCompile(`^[A-Za-z0-9-]{1,63}$`).MatchString(host) {
		return "", "", say.T("{0} is not the name of a domain controller, like dc1.corp.example.ge", text)
	}
	return host, port, nil
}

// roots reads the certificates that are trusted. nil: those of the system.
func (s *Settings) roots() (*x509.CertPool, error) {
	if strings.TrimSpace(s.CA) == "" {
		return nil, nil
	}
	pool, n := x509.NewCertPool(), 0
	for rest := []byte(s.CA); ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return nil, say.T("Only certificates belong here, but there is also: {0}", b.Type)
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, say.T("The certificate cannot be read: {0}", err.Error())
		}
		pool.AddCert(c)
		n++
	}
	if n == 0 {
		return nil, say.T("The certificate must be in PEM format. It begins with -----BEGIN CERTIFICATE-----")
	}
	return pool, nil
}
