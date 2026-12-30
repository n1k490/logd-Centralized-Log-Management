package ad

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"logd/internal/ldap"
	"logd/internal/ldap/ldaptest"
	"logd/internal/say"
)

const base = "DC=corp,DC=example,DC=ge"

func sids(rids ...uint32) (out []string) {
	for _, r := range rids {
		out = append(out, ldaptest.SID(r))
	}
	return append(out, "\x01\x01\x00\x00\x00\x00\x00\x05\x0b\x00\x00\x00") // S-1-5-11, everybody has it
}

// domain is a small company. Its groups contain other groups, the controller resolves that itself.
func domain(ca *ldaptest.CA) *ldaptest.Server {
	person := func(rid uint32, account, display string) ldaptest.Entry {
		return ldaptest.Entry{"dn": {"CN=" + account + ",CN=Users," + base}, "objectClass": {"top", "person", "user"}, "objectCategory": {"person"}, "sAMAccountName": {account}, "displayName": {display}, "cn": {account}, "objectSid": {ldaptest.SID(rid)}}
	}
	group := func(rid uint32, name, cn string) ldaptest.Entry {
		return ldaptest.Entry{"dn": {"CN=" + cn + ",OU=Groups," + base}, "objectClass": {"top", "group"}, "objectCategory": {"group"}, "sAMAccountName": {name}, "cn": {cn}, "objectSid": {ldaptest.SID(rid)}}
	}
	s := &ldaptest.Server{Domain: "CORP", Base: base,
		Entries: []ldaptest.Entry{
			{"dn": {base}, "objectClass": {"domain"}, "lockoutThreshold": {"5"}, "lockOutObservationWindow": {"-18000000000"}},
			person(1101, "Nika", "Nika G."), person(1102, "giorgi", "გიორგი"), person(1103, "luka", ""), person(1104, "დათო", "დათო დ."), person(1105, "off", ""), person(1106, "odd", ""),
			group(513, "Domain Users", "Domain Users"), group(1201, "logd-admins", "logd-admins"), group(1202, "logd-editors", "logd-editors"), group(1203, "NOC", "Network people"), group(1204, "ლოგები", "ლოგები"), group(1205, "*)(objectClass=*", "odd"),
			{"dn": {"CN=Public Key Services,CN=Services,CN=Configuration," + base}, "objectClass": {"container"}},
			{"dn": {"CN=Corp CA,CN=Certification Authorities,CN=Public Key Services,CN=Services,CN=Configuration," + base}, "objectClass": {"certificationAuthority"}, "cACertificate": {string(ca.Cert.Raw)}},
		},
		People: []ldaptest.Person{
			{Account: "Nika", Password: "right-1", SIDs: sids(1101, 513, 1201)}, {Account: "giorgi", Password: "right-2", SIDs: sids(1102, 513, 1203, 1202)}, {Account: "luka", Password: "right-3", SIDs: sids(1103, 513)}, {Account: "დათო", Password: "პაროლი-1", SIDs: sids(1104, 513, 1204)},
			{Account: "off", Password: "right-5", Why: "533"}, {Account: "old", Password: "right-6", Why: "773"}, {Account: "late", Password: "right-7", Why: "530"}, {Account: "gone", Password: "right-8", Why: "701"}, {Account: "locked", Password: "right-9", Why: "775"},
			{Account: "odd", Password: "right-0", SIDs: sids(1106, 1205)},
		}}
	return s
}

func settings(ca *ldaptest.CA) *Settings {
	s := Default()
	s.On, s.Domain, s.Servers, s.CA = true, "corp.example.ge", []string{"dc1.corp.example.ge"}, ca.PEM
	s.Groups = []Group{{"logd-admins", "admin"}, {`CORP\Logd-Editors`, "editor"}, {"ლოგები", "viewer"}, {"NOC", "viewer"}}
	return &s
}

// client reaches the test servers under their names in the domain.
func client(servers map[string]*ldaptest.Server) *Client {
	return &Client{Connect: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		s := servers[host]
		if s == nil {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		if port == "636" {
			return net.Dial(network, s.Secure)
		}
		return net.Dial(network, s.Addr)
	}}
}

func TestLogin(t *testing.T) {
	ca := ldaptest.NewCA(t, "Corp CA")
	dc := domain(ca)
	dc.Start(t, ca, "dc1.corp.example.ge")
	c, s := client(map[string]*ldaptest.Server{"dc1.corp.example.ge": dc}), settings(ca)
	ctx := context.Background()
	for _, security := range []string{ldap.TLS, ldap.StartTLS} {
		s.Security = security
		for _, x := range []struct{ name, password, who, display, role string }{
			{"nika", "right-1", "nika@corp.example.ge", "Nika G.", "admin"},
			{" NIKA ", "right-1", "nika@corp.example.ge", "Nika G.", "admin"},
			{"Nika@Corp.Example.GE", "right-1", "nika@corp.example.ge", "Nika G.", "admin"},
			{`corp\nika`, "right-1", "nika@corp.example.ge", "Nika G.", "admin"},
			{"giorgi", "right-2", "giorgi@corp.example.ge", "გიორგი", "editor"}, // in two groups, the higher role counts
			{"luka", "right-3", "luka@corp.example.ge", "luka", ""},
			{"დათო", "პაროლი-1", "დათო@corp.example.ge", "დათო დ.", "viewer"},
		} {
			p, err := c.Login(ctx, s, x.name, x.password)
			if err != nil || p.Name != x.who || p.Display != x.display || s.Role(p.Groups) != x.role {
				t.Errorf("%s: %q: %+v, %v", security, x.name, p, err)
			}
		}
	}
	for _, x := range []struct{ name, password, want string }{
		{"nika", "wrong", "Wrong user name or password"}, {"nobody", "right-1", "Wrong user name or password"}, {"nika", "", "Wrong user name or password"}, {"", "right-1", "Wrong user name or password"},
		{"off", "wrong", "Wrong user name or password"}, {"off", "right-5", "disabled"}, {"old", "right-6", "The password has expired"}, {"late", "right-7", "at this time"}, {"gone", "right-8", "has expired in the domain"}, {"locked", "x", "is locked"},
	} {
		p, err := c.Login(ctx, s, x.name, x.password)
		if err == nil || !strings.Contains(err.Error(), x.want) || (err == Wrong) != strings.HasPrefix(x.want, "Wrong") || p != nil {
			t.Errorf("%q: %v", x.name, err)
		}
		var d Down
		if errors.As(err, &d) {
			t.Errorf("%q: %v is about the person", x.name, err)
		}
	}
	// names that must not reach the controller, because they mean something else there
	n := len(dc.Binds())
	for _, x := range []string{"*", "a*", "a,b", "cn=nika,dc=corp", "a@b@c", `a\b\c`, `corp\`, "@corp", "nika@", `\nika`, `a\b@c`, "a\x00b", "a\nb", strings.Repeat("a", 300), "\xff"} {
		if _, err := c.Login(ctx, s, x, "right-1"); err != Wrong {
			t.Errorf("%q: %v", x, err)
		}
	}
	if m := len(dc.Binds()); m != n {
		t.Errorf("%d strange names reached the controller", m-n)
	}
	if x := c.State(); x.Good == 0 || x.Error != nil {
		t.Errorf("%+v", x)
	}
}

func TestOldController(t *testing.T) { // it does not know who has logged in, or does not tell the groups of the login
	ca := ldaptest.NewCA(t, "Corp CA")
	for _, how := range []string{"no name", "no groups"} {
		dc := domain(ca)
		dc.NoWho, dc.NoRoot = how == "no name", how == "no groups"
		if dc.NoRoot { // then the entry of the person has them
			dc.Entries[2]["tokenGroups"] = sids(513, 1203, 1202)
		}
		dc.Start(t, ca, "dc1.corp.example.ge")
		c, s := client(map[string]*ldaptest.Server{"dc1.corp.example.ge": dc}), settings(ca)
		p, err := c.Login(context.Background(), s, "giorgi", "right-2")
		if err != nil || p.Name != "giorgi@corp.example.ge" || p.Display != "გიორგი" || s.Role(p.Groups) != "editor" {
			t.Errorf("%s: %+v, %v", how, p, err)
		}
	}
}

func TestSeveralControllers(t *testing.T) {
	ca, other := ldaptest.NewCA(t, "Corp CA"), ldaptest.NewCA(t, "Some CA")
	good, strange, mute := domain(ca), domain(ca), domain(ca)
	good.Start(t, ca, "dc3.corp.example.ge")
	strange.Start(t, other, "dc2.corp.example.ge")
	mute.Mute = true
	mute.Start(t, ca, "dc4.corp.example.ge")
	c, s := client(map[string]*ldaptest.Server{"dc3.corp.example.ge": good, "dc2.corp.example.ge": strange, "dc4.corp.example.ge": mute}), settings(ca)
	ctx := context.Background()

	s.Servers = []string{"dc1.corp.example.ge", "dc2.corp.example.ge", "dc3.corp.example.ge"} // off, with a wrong certificate, good
	if p, err := c.Login(ctx, s, "nika", "right-1"); err != nil || p.Name != "nika@corp.example.ge" {
		t.Error(p, err)
	}
	if n := strange.Binds(); len(n) > 0 {
		t.Error("the password went to a server that is not trusted")
	}
	if _, err := c.Login(ctx, s, "nika", "wrong"); err != Wrong {
		t.Error(err)
	}
	if n := good.Binds(); len(n) != 2 {
		t.Error("a wrong password was tried more than once:", n)
	}
	if l, _ := c.servers(ctx, s); !slices.Equal(l, []string{"dc3.corp.example.ge", "dc1.corp.example.ge", "dc2.corp.example.ge"}) {
		t.Error("those that do not answer come last:", l)
	}

	s.Servers = s.Servers[:2]
	_, err := c.Login(ctx, s, "nika", "right-1")
	var d Down
	if !errors.As(err, &d) || err.Error() != "DNS does not know the name dc1.corp.example.ge" {
		t.Errorf("%T %v", err, err)
	}
	if x := c.State(); x.Error == nil || x.Error.String() != err.Error() || x.Bad == 0 {
		t.Errorf("%+v", x)
	}
	for range 5 { // that the domain is off is not the fault of the person
		if _, err := c.Login(ctx, s, "nika", "right-1"); !errors.As(err, &d) {
			t.Fatal(err)
		}
	}

	// through DNS
	s.Servers = nil
	c.Find = func(ctx context.Context, domain string) ([]string, error) {
		return map[string][]string{"corp.example.ge": {"dc3.corp.example.ge"}}[domain], nil
	}
	if _, err := c.Login(ctx, s, "nika", "right-1"); err != nil {
		t.Error(err)
	}
	s.Domain = "corp.local"
	if _, err := c.Login(ctx, s, "nika", "right-1"); !errors.As(err, &d) || !strings.Contains(err.Error(), "DNS does not know") {
		t.Error(err)
	}

	// one that takes connections and says nothing
	s = settings(ca)
	s.Servers = []string{"dc4.corp.example.ge", "dc3.corp.example.ge"}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	at := time.Now()
	r := c.Test(short, s, "", "")
	if time.Since(at) > 3*time.Second || r.Servers[0].Error == nil || !strings.Contains(r.Servers[0].Error.String(), "did not answer in time") || r.Servers[1].Error != nil {
		t.Errorf("%v %+v", time.Since(at), r)
	}
}

func TestCertificates(t *testing.T) {
	ca, other := ldaptest.NewCA(t, "Corp CA"), ldaptest.NewCA(t, "Some CA")
	dc := domain(ca)
	dc.Start(t, ca, "dc1.corp.example.ge")
	wrong := domain(ca)
	wrong.Start(t, ca, "server7.corp.example.ge")
	c := client(map[string]*ldaptest.Server{"dc1.corp.example.ge": dc, "dc2.corp.example.ge": wrong})
	ctx := context.Background()
	test := func(change func(*Settings), want string) *Report {
		t.Helper()
		s := settings(ca)
		change(s)
		r := c.Test(ctx, s, "nika", "right-1")
		got := ""
		if e := r.Servers[0].Error; e != nil {
			got = e.String()
		}
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%q instead of %q", got, want)
		}
		if (want == "") != (r.Person == "nika@corp.example.ge") {
			t.Errorf("person %q, error %v", r.Person, r.Error)
		}
		return r
	}
	r := test(func(s *Settings) {}, "")
	p := r.Servers[0]
	if p.TLS != "TLS 1.3" || !p.Cert.Good || p.Cert.Issuer != "Corp CA" || p.Cert.CA != ca.PEM || !slices.Equal(p.Cert.Names, []string{"dc1.corp.example.ge"}) || len(p.Cert.Print) != 64 {
		t.Errorf("%+v %+v", p, p.Cert)
	}
	n := len(dc.Binds())
	r = test(func(s *Settings) { s.CA = other.PEM }, "not trusted here. It was signed by Corp CA")
	if len(dc.Binds()) != n {
		t.Error("the password went to a server that is not trusted")
	}
	leaf := r.Servers[0].Cert
	if leaf.Good || !leaf.Helps || leaf.CA != "" || leaf.PEM == "" {
		t.Errorf("%+v", leaf)
	}
	test(func(s *Settings) { s.CA = "" }, "It was signed by Corp CA") // the system does not know it either
	// a person trusts just this certificate; then the CA is found in the domain
	r = test(func(s *Settings) { s.CA = leaf.PEM }, "")
	if x := r.Servers[0].Cert; x.CA != ca.PEM || x.CAUntil < x.Until {
		t.Errorf("%+v", x)
	}
	r = test(func(s *Settings) { s.CA, s.Trust = "", true }, "")
	if x := r.Servers[0].Cert; x.Good || x.CA != ca.PEM {
		t.Errorf("%+v", x)
	}
	r = test(func(s *Settings) { s.Servers = []string{"dc2.corp.example.ge"} }, "is for another name: server7.corp.example.ge")
	if x := r.Servers[0].Cert; x.Good || x.Helps {
		t.Errorf("to trust a certificate for another name does not help: %+v", x)
	}
	if x := c.State(); x.Good != 0 || x.Bad != 0 { // tests do not count
		t.Errorf("%+v", x)
	}
	dc.NoCert.Store(true)
	test(func(s *Settings) {}, "dc1.corp.example.ge does not begin the encryption. Most likely it has no certificate")
	test(func(s *Settings) { s.Security = ldap.StartTLS }, "dc1.corp.example.ge does not begin the encryption. Most likely it has no certificate")
	dc.NoCert.Store(false)
	// without encryption the controller refuses to take the password
	s := settings(ca)
	s.Security = ldap.None
	if r := c.Test(ctx, s, "nika", "right-1"); r.Servers[0].Error != nil || r.Servers[0].Cert != nil || r.Servers[0].TLS != "" || r.Error == nil || !strings.Contains(r.Error.String(), "takes passwords only with encryption") {
		t.Errorf("%+v", r)
	}
	dc.Open.Store(true)
	if r := c.Test(ctx, s, "nika", "right-1"); r.Role != "admin" {
		t.Errorf("%+v", r)
	}
}

func TestReport(t *testing.T) {
	ca := ldaptest.NewCA(t, "Corp CA")
	dc := domain(ca)
	dc.Start(t, ca, "dc1.corp.example.ge")
	c, s := client(map[string]*ldaptest.Server{"dc1.corp.example.ge": dc}), settings(ca)
	ctx := context.Background()
	r := c.Test(ctx, s, "", "") // without a name: only the connection
	if len(r.Servers) != 1 || r.Servers[0].Error != nil || r.Error != nil || r.Person != "" || len(dc.Binds()) != 0 {
		t.Errorf("%+v", r)
	}
	s.Groups = append(s.Groups, Group{"logd-typo", "viewer"}, Group{"cn=network people,ou=groups," + base, "viewer"}, Group{sid([]byte(ldaptest.SID(1202))), "viewer"}, Group{"Network people", "admin"})
	r = c.Test(ctx, s, "giorgi", "right-2")
	want := []string{`CORP\Logd-Editors`, "NOC", "cn=network people,ou=groups," + base, sid([]byte(ldaptest.SID(1202)))}
	if r.Error != nil || r.Role != "editor" || !slices.Equal(r.Because, want) || !slices.Equal(r.Missing, []string{"logd-typo", "Network people"}) || !slices.Equal(r.Groups, []string{"Domain Users", "logd-editors", "NOC"}) {
		t.Errorf("%+v", r)
	}
	if *r.Lock != (Lock{5, 30, 3}) {
		t.Errorf("%+v", r.Lock)
	}
	r = c.Test(ctx, s, "giorgi", "wrong")
	if r.Error == nil || r.Error.String() != "Wrong user name or password" || r.Servers[0].Error != nil {
		t.Errorf("%+v", r)
	}
	s.Domain = "example.ge"
	if r = c.Test(ctx, s, "giorgi", "right-2"); r.Servers[0].Error == nil || r.Servers[0].Error.String() != "This controller belongs to the domain corp.example.ge" {
		t.Errorf("%+v", r)
	}
	// somebody who calls a group like a filter gets nothing by it
	s = settings(ca)
	if p, err := c.Login(ctx, s, "odd", "right-0"); err != nil || len(p.Groups) != 0 {
		t.Error(p, err)
	}
	s.Groups = append(s.Groups, Group{"*", "admin"})
	if p, err := c.Login(ctx, s, "luka", "right-3"); err != nil || len(p.Groups) != 0 {
		t.Error("a star is not every group:", p, err)
	}
}

// The domain locks an account after five wrong passwords. That must never happen from here.
func TestNoLock(t *testing.T) {
	ca := ldaptest.NewCA(t, "Corp CA")
	dc := domain(ca)
	dc.Start(t, ca, "dc1.corp.example.ge")
	c, s := client(map[string]*ldaptest.Server{"dc1.corp.example.ge": dc}), settings(ca)
	ctx := context.Background()
	var all sync.WaitGroup
	for i := range 60 { // many at the same time, with all ways to write the name
		all.Add(1)
		go func() {
			defer all.Done()
			c.Login(ctx, s, []string{"nika", "NIKA", "nika@corp.example.ge", `CORP\nika`, " nika "}[i%5], "wrong")
		}()
	}
	all.Wait()
	if n := len(dc.Binds()); n != 3 {
		t.Errorf("%d attempts reached the domain", n)
	}
	_, err := c.Login(ctx, s, "nika", "right-1")
	var w Wait
	if !errors.As(err, &w) || time.Duration(w) < 29*time.Minute || time.Duration(w) > 30*time.Minute || !strings.Contains(err.Error(), "Try again in 30 min.") || say.From(err).F == "" {
		t.Errorf("%T %v", err, err)
	}
	if _, err := c.Login(ctx, s, "giorgi", "right-2"); err != nil {
		t.Error("somebody else is not affected:", err)
	}
	// time goes by
	c.tries["nika"].last = time.Now().Add(-30 * time.Minute)
	for range 3 { // a right password forgets the wrong ones
		c.Login(ctx, s, "nika", "wrong")
		c.Login(ctx, s, "nika", "wrong")
		if _, err := c.Login(ctx, s, "nika", "right-1"); err != nil {
			t.Fatal(err)
		}
	}
	for range 10 { // a right password of an account that cannot log in is not an attempt to guess
		if _, err := c.Login(ctx, s, "off", "right-5"); err == nil || err == Wrong || errors.As(err, &w) {
			t.Fatal(err)
		}
	}
	// the browser goes away while the controller thinks: the attempt still counts
	gone, cancel := context.WithCancel(ctx)
	cancel()
	for range 5 {
		c.Login(gone, s, "luka", "wrong")
	}
	if n := c.tries["luka"].wrong; n != 3 {
		t.Errorf("%d attempts were counted", n)
	}
	// ten screens in a room log in at the same moment with the same account
	for range 10 {
		all.Add(1)
		go func() {
			defer all.Done()
			if _, err := c.Login(ctx, s, "დათო", "პაროლი-1"); err != nil {
				t.Error(err)
			}
		}()
	}
	all.Wait()
	if len(c.tries) != 1 { // only luka
		t.Errorf("%+v", c.tries)
	}
	for _, x := range []struct {
		lock    *Lock
		allowed int
		window  time.Duration
	}{{nil, 3, 30 * time.Minute}, {&Lock{After: 0, Minutes: 30}, 10, 15 * time.Minute}, {&Lock{After: 1, Minutes: 10}, 1, 10 * time.Minute}, {&Lock{After: 3, Minutes: 10}, 2, 10 * time.Minute}, {&Lock{After: 5, Minutes: 15}, 3, 15 * time.Minute}, {&Lock{After: 50, Minutes: 99999}, 5, 24 * time.Hour}, {&Lock{After: 4, Minutes: 0}, 3, time.Minute}} {
		if n, w := x.lock.limits(); n != x.allowed || w != x.window {
			t.Errorf("%+v: %d, %v", x.lock, n, w)
		}
	}
}

func TestSettings(t *testing.T) {
	ca := ldaptest.NewCA(t, "Corp CA")
	if err := settings(ca).Check(); err != nil {
		t.Error(err)
	}
	d := Default()
	if err := d.Check(); err != nil {
		t.Error("the usual settings must be good:", err)
	}
	for want, change := range map[string]func(*Settings){
		"full name of the domain":  func(s *Settings) { s.Domain = "CORP" },
		"Write the full name":      func(s *Settings) { s.Domain = "" },
		"at least one group":       func(s *Settings) { s.Groups = nil },
		"is there twice":           func(s *Settings) { s.Groups = append(s.Groups, Group{" LOGD-admins ", "viewer"}) },
		"A group needs a name":     func(s *Settings) { s.Groups[0].Name = " " },
		"The role must be":         func(s *Settings) { s.Groups[0].Role = "root" },
		"must be starttls":         func(s *Settings) { s.Security = "ssl" },
		"1 hour to 30 days":        func(s *Settings) { s.Hours = 0 },
		"PEM format":               func(s *Settings) { s.CA = "hello" },
		"cannot be read":           func(s *Settings) { s.CA = "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n" },
		"Only certificates belong": func(s *Settings) { s.CA += "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n" },
		"is not the name of":       func(s *Settings) { s.Servers = []string{"ldap://dc1"} },
	} {
		s := settings(ca)
		change(s)
		if err := s.Check(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	s := settings(ca)
	s.Domain = " Corp.Example.GE. "
	if err := s.Check(); err != nil || s.Domain != "corp.example.ge" {
		t.Error(s.Domain, err)
	}
	for text, want := range map[string]string{"dc1": "dc1 636", "dc1.corp.ge:3269": "dc1.corp.ge 3269", "10.1.2.3": "10.1.2.3 636", "[2001:db8::1]:636": "2001:db8::1 636", "2001:db8::1": "2001:db8::1 636", "dc1:0": "", "dc 1": "", "": "", "dc1/x": ""} {
		h, p, err := s.address(text)
		if got := h + " " + p; err == nil && got != want || err != nil && want != "" {
			t.Errorf("%q: %q %v", text, got, err)
		}
	}
	if r := s.Role([]string{"noc", "LOGD-ADMINS"}); r != "admin" {
		t.Error(r)
	}
	if r := s.Role([]string{"other"}); r != "" {
		t.Error(r)
	}
	c := s.Clone()
	c.Groups[0].Role, c.Servers[0] = "viewer", "x"
	if s.Groups[0].Role != "admin" || s.Servers[0] == "x" {
		t.Error("the copy shares something")
	}
}

func TestSID(t *testing.T) {
	for _, x := range []string{"S-1-5-11", "S-1-5-21-1000-2000-3000-1101", "S-1-5-32-544", "S-1-5-21-4294967295-1-2-500", "S-1-16-12288"} {
		if got := sid(bytesOf(x)); got != x {
			t.Error(x, got)
		}
	}
	for _, b := range []string{"", "\x01", "\x01\x05\x00\x00\x00\x00\x00\x05\x01", "\x02\x00\x00\x00\x00\x00\x00\x05"} {
		if got := sid([]byte(b)); got != "" {
			t.Errorf("%q", got)
		}
	}
}

// A real domain, see dev: LOGD_TEST_AD=dc1.corp.example.ge LOGD_TEST_AD_CA=ca.pem
func TestReal(t *testing.T) {
	host := os.Getenv("LOGD_TEST_AD")
	if host == "" {
		t.Skip("LOGD_TEST_AD is not set")
	}
	ca, err := os.ReadFile(os.Getenv("LOGD_TEST_AD_CA"))
	if err != nil {
		t.Fatal(err)
	}
	s := settings(&ldaptest.CA{PEM: string(ca)})
	s.Servers = []string{host}
	c := &Client{}
	for _, security := range []string{ldap.TLS, ldap.StartTLS} {
		s.Security = security
		for _, x := range []struct{ name, password, who, role, err string }{
			{"nika", "Nika-Pass-1", "nika@corp.example.ge", "admin", ""}, {`CORP\giorgi`, "Giorgi-Pass-1", "giorgi@corp.example.ge", "editor", ""}, {"ana@corp.example.ge", "Ana-Pass-1", "ana@corp.example.ge", "", ""}, {"luka", "Luka-Pass-1", "luka@corp.example.ge", "", ""}, {"დათო", "Dato-Pass-1", "დათო@corp.example.ge", "viewer", ""},
			{"nika", "wrong", "", "", "Wrong user name or password"}, {"nobody", "x", "", "", "Wrong user name or password"}, {"old", "Old-Pass-1", "", "", "disabled"}, {"must", "Must-Pass-1", "", "", "The password has expired"},
		} {
			p, err := c.Login(context.Background(), s, x.name, x.password)
			if x.err != "" {
				if err == nil || !strings.Contains(err.Error(), x.err) {
					t.Errorf("%s %s: %v", security, x.name, err)
				}
			} else if err != nil || p.Name != x.who || s.Role(p.Groups) != x.role {
				t.Errorf("%s %s: %+v, %v", security, x.name, p, err)
			}
		}
	}
	r := c.Test(context.Background(), s, "giorgi", "Giorgi-Pass-1")
	t.Logf("%+v %+v %+v", r, r.Servers[0], r.Lock)
}
