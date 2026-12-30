// Package ldaptest is a small server for tests that behaves like a domain controller. It reads and writes the messages with encoding/asn1,
// so it does not share the mistakes of package ldap.
package ldaptest

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Entry is something in the directory. The first name in Names is its DN.
type Entry map[string][]string

// Person can log in.
type Person struct {
	Account  string
	Password string
	Why      string   // the code of Active Directory if he cannot log in although the password is right, like 533
	SIDs     []string // his own and those of his groups, binary
}

// Server is one domain controller.
type Server struct {
	Addr    string // host:port, plain or for STARTTLS
	Secure  string // host:port with TLS
	CA      *CA
	Domain  string // CORP
	Base    string // DC=corp,DC=example,DC=ge
	Entries []Entry
	People  []Person
	Open    atomic.Bool // passwords also without encryption
	Mute    bool        // takes connections and says nothing
	NoWho   bool        // does not know who has logged in
	NoRoot  bool        // does not tell the groups of a login
	NoCert  atomic.Bool // has no certificate, so there is no encryption

	mu    sync.Mutex
	binds []string
	list  []net.Listener
}

// Binds returns the names that have tried to log in.
func (s *Server) Binds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.binds...)
}

// SID makes a binary SID of the domain.
func SID(rid uint32) string {
	b := []byte{1, 5, 0, 0, 0, 0, 0, 5}
	for _, n := range []uint32{21, 1000, 2000, 3000, rid} {
		b = binary.LittleEndian.AppendUint32(b, n)
	}
	return string(b)
}

// Start listens on this machine. The certificate is for the given name.
func (s *Server) Start(t testing.TB, ca *CA, name string) {
	s.CA = ca
	plain, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	secure, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conf := &tls.Config{Certificates: []tls.Certificate{ca.Issue(t, name, time.Now().Add(24*time.Hour))}}
	s.Addr, s.Secure, s.list = plain.Addr().String(), secure.Addr().String(), []net.Listener{plain, secure}
	for _, l := range s.list {
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go s.serve(c, conf, l == secure)
			}
		}()
	}
	t.Cleanup(s.Stop)
}

func (s *Server) Stop() {
	for _, l := range s.list {
		l.Close()
	}
}

const context2 = asn1.ClassContextSpecific

func raw(class, tag int, compound bool, parts ...[]byte) []byte {
	b, err := asn1.Marshal(asn1.RawValue{Class: class, Tag: tag, IsCompound: compound, Bytes: bytes.Join(parts, nil)})
	if err != nil {
		panic(err)
	}
	return b
}
func octets(s string) []byte { return raw(asn1.ClassUniversal, asn1.TagOctetString, false, []byte(s)) }
func sequence(parts ...[]byte) []byte {
	return raw(asn1.ClassUniversal, asn1.TagSequence, true, parts...)
}
func set(parts ...[]byte) []byte         { return raw(asn1.ClassUniversal, asn1.TagSet, true, parts...) }
func op(tag int, parts ...[]byte) []byte { return raw(asn1.ClassApplication, tag, true, parts...) }

func result(tag, code int, text string, more ...[]byte) []byte {
	e, _ := asn1.Marshal(asn1.Enumerated(code))
	return op(tag, append([][]byte{e, octets(""), octets(text)}, more...)...)
}

func split(b []byte) (out []asn1.RawValue) {
	for len(b) > 0 {
		var v asn1.RawValue
		rest, err := asn1.Unmarshal(b, &v)
		if err != nil {
			panic(err)
		}
		out, b = append(out, v), rest
	}
	return out
}

func message(r *bufio.Reader) ([]byte, error) {
	head, err := r.Peek(2)
	if err != nil {
		return nil, err
	}
	n, k := int(head[1]), 2
	if n >= 0x80 {
		k += n & 0x7f
		if head, err = r.Peek(k); err != nil {
			return nil, err
		}
		n = 0
		for _, c := range head[2:] {
			n = n<<8 | int(c)
		}
	}
	b := make([]byte, k+n)
	_, err = io.ReadFull(r, b)
	return b, err
}

func (s *Server) serve(c net.Conn, conf *tls.Config, secure bool) {
	defer func() { c.Close() }()
	if s.Mute {
		io.Copy(io.Discard, c)
		return
	}
	if secure && s.NoCert.Load() { // Windows takes the first message and then ends the connection
		c.Read(make([]byte, 100))
		return
	}
	if secure {
		c = tls.Server(c, conf)
	}
	r := bufio.NewReader(c)
	var me *Person
	for {
		b, err := message(r)
		if err != nil {
			return
		}
		parts := split(split(b)[0].Bytes)
		send := func(op []byte) { c.Write(sequence(parts[0].FullBytes, op)) }
		q := split(parts[1].Bytes)
		switch parts[1].Tag {
		case 0: // bind
			me = nil
			name, password := string(q[1].Bytes), string(q[2].Bytes)
			s.mu.Lock()
			s.binds = append(s.binds, name)
			s.mu.Unlock()
			switch p := s.find(name); {
			case !s.Open.Load() && !secure:
				send(result(1, 8, "00002028: LdapErr: DSID-0C0903A9, comment: The server requires binds to turn on integrity checking, data 0, v4563\x00"))
			case password == "":
				send(result(1, 0, "")) // anonymous, and called a success
			case p == nil:
				send(result(1, 49, refusal("525")))
			case p.Why == "775":
				send(result(1, 49, refusal("775")))
			case p.Password != password:
				send(result(1, 49, refusal("52e")))
			case p.Why != "":
				send(result(1, 49, refusal(p.Why)))
			default:
				me = p
				send(result(1, 0, ""))
			}
		case 2: // unbind
			return
		case 3:
			s.search(q, me, send)
		case 23:
			switch string(q[0].Bytes) {
			case "1.3.6.1.4.1.1466.20037":
				if s.NoCert.Load() {
					send(result(24, 52, "00000000: LdapErr: DSID-0C09133B, comment: Error initializing SSL/TLS, data 0, v4563\x00"))
					continue
				}
				send(result(24, 0, ""))
				c = tls.Server(c, conf)
				r, secure = bufio.NewReader(c), true
			case "1.3.6.1.4.1.4203.1.11.3":
				who := ""
				if me != nil {
					who = "u:" + s.Domain + `\` + me.Account
				}
				if s.NoWho {
					send(result(24, 2, "unknown"))
				} else {
					send(result(24, 0, "", raw(context2, 11, false, []byte(who))))
				}
			default:
				send(result(24, 2, "unknown"))
			}
		}
	}
}

func refusal(code string) string {
	return "80090308: LdapErr: DSID-0C09042A, comment: AcceptSecurityContext error, data " + code + ", v4563\x00"
}

func (s *Server) find(name string) *Person {
	for i := range s.People {
		p := &s.People[i]
		dns := strings.ReplaceAll(strings.TrimPrefix(s.Base, "DC="), ",DC=", ".")
		if strings.EqualFold(name, p.Account+"@"+dns) || strings.EqualFold(name, s.Domain+`\`+p.Account) {
			return p
		}
	}
	return nil
}

func (s *Server) search(q []asn1.RawValue, me *Person, send func([]byte)) {
	base := string(q[0].Bytes)
	var scope asn1.Enumerated
	asn1.Unmarshal(q[1].FullBytes, &scope)
	limit := 0
	asn1.Unmarshal(q[3].FullBytes, &limit)
	var names []string
	for _, v := range split(q[7].Bytes) {
		names = append(names, string(v.Bytes))
	}
	if base == "" {
		e := Entry{"dn": {""}, "defaultNamingContext": {s.Base}, "configurationNamingContext": {"CN=Configuration," + s.Base}, "objectClass": {"top"}}
		if me != nil && !s.NoRoot {
			e["tokenGroups"] = me.SIDs
		}
		send(show(e, names))
		send(result(5, 0, ""))
		return
	}
	if me == nil {
		send(result(5, 1, "000004DC: LdapErr: DSID-0C090A5C, comment: In order to perform this operation a successful bind must be completed on the connection."))
		return
	}
	found, n := false, 0
	for _, e := range s.Entries {
		dn := e["dn"][0]
		found = found || strings.EqualFold(dn, base)
		if scope == 0 && !strings.EqualFold(dn, base) || scope == 2 && !strings.HasSuffix(strings.ToLower(","+dn), strings.ToLower(","+base)) || !fits(e, q[6]) {
			continue
		}
		if n++; n > limit {
			send(result(5, 4, "too many"))
			return
		}
		send(show(e, names))
	}
	if !found {
		send(result(5, 32, "0000208D: NameErr"))
		return
	}
	send(raw(asn1.ClassApplication, 19, true, octets("ldap://ForestDnsZones"))) // a reference, as Active Directory sends them
	send(result(5, 0, ""))
}

func show(e Entry, names []string) []byte {
	var list [][]byte
	for _, n := range names {
		if v := e[n]; len(v) > 0 {
			var vals [][]byte
			for _, x := range v {
				vals = append(vals, octets(x))
			}
			list = append(list, sequence(octets(n), set(vals...)))
		}
	}
	return op(4, octets(e["dn"][0]), sequence(list...))
}

func fits(e Entry, f asn1.RawValue) bool {
	switch f.Tag {
	case 0, 1:
		for _, x := range split(f.Bytes) {
			if fits(e, x) != (f.Tag == 0) {
				return f.Tag == 1
			}
		}
		return f.Tag == 0
	case 3:
		p := split(f.Bytes)
		name, want := string(p[0].Bytes), string(p[1].Bytes)
		if strings.EqualFold(name, "distinguishedName") {
			name = "dn"
		}
		for _, v := range e[name] {
			if v == want || name != "objectSid" && strings.EqualFold(v, want) {
				return true
			}
		}
		return false
	case 7:
		return len(e[string(f.Bytes)]) > 0
	}
	panic("unknown filter")
}

/* ---------- certificates ---------- */

// CA signs certificates.
type CA struct {
	Cert *x509.Certificate
	PEM  string
	key  *ecdsa.PrivateKey
}

func NewCA(t testing.TB, name string) *CA {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(1000 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	b, err := x509.CreateCertificate(rand.Reader, c, c, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, err = x509.ParseCertificate(b)
	if err != nil {
		t.Fatal(err)
	}
	return &CA{c, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b})), k}
}

// Issue makes a certificate for a server.
func (ca *CA) Issue(t testing.TB, name string, until time.Time) tls.Certificate {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-47 * time.Hour), NotAfter: until, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if ip := net.ParseIP(name); ip != nil {
		c.IPAddresses = []net.IP{ip}
	} else {
		c.DNSNames = []string{name}
	}
	b, err := x509.CreateCertificate(rand.Reader, c, ca.Cert, &k.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{b}, PrivateKey: k}
}
