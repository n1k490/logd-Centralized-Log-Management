package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"logd/internal/ad"
	"logd/internal/ldap/ldaptest"
	"logd/internal/state"
)

const dcBase = "DC=corp,DC=example,DC=ge"

// company is a domain with a few people. The password of everybody is "NAME in the domain".
func company(t *testing.T, ca *ldaptest.CA) *ldaptest.Server {
	s := &ldaptest.Server{Domain: "CORP", Base: dcBase, Entries: []ldaptest.Entry{{"dn": {dcBase}, "objectClass": {"domain"}, "lockoutThreshold": {"5"}, "lockOutObservationWindow": {"-18000000000"}}}}
	groups := map[string]uint32{"admins": 1201, "editors": 1202, "viewers": 1203}
	for g, rid := range groups {
		s.Entries = append(s.Entries, ldaptest.Entry{"dn": {"CN=" + g + "," + dcBase}, "objectClass": {"group"}, "sAMAccountName": {g}, "objectSid": {ldaptest.SID(rid)}})
	}
	for i, x := range []struct{ name, display, group, why string }{{"nika", "ნიკა გ.", "admins", ""}, {"giorgi", "Giorgi K.", "editors", ""}, {"ana", "", "viewers", ""}, {"luka", "Luka", "", ""}, {"off", "", "viewers", "533"}} {
		rid := uint32(1101 + i)
		s.Entries = append(s.Entries, ldaptest.Entry{"dn": {"CN=" + x.name + "," + dcBase}, "objectClass": {"user"}, "objectCategory": {"person"}, "sAMAccountName": {x.name}, "displayName": {x.display}, "cn": {x.name}, "objectSid": {ldaptest.SID(rid)}})
		p := ldaptest.Person{Account: x.name, Password: x.name + " in the domain", Why: x.why, SIDs: []string{ldaptest.SID(rid)}}
		if x.group != "" {
			p.SIDs = append(p.SIDs, ldaptest.SID(groups[x.group]))
		}
		s.People = append(s.People, p)
	}
	s.Start(t, ca, "dc1.corp.example.ge")
	return s
}

func domainSettings(ca *ldaptest.CA, change func(*ad.Settings)) string {
	a := ad.Default()
	a.On, a.Domain, a.Servers, a.CA = true, "corp.example.ge", []string{"dc1.corp.example.ge"}, ca.PEM
	a.Groups = []ad.Group{{Name: "admins", Role: state.Admin}, {Name: "editors", Role: state.Editor}, {Name: "viewers", Role: state.Viewer}}
	if change != nil {
		change(&a)
	}
	b, _ := json.Marshal(a)
	return string(b)
}

func (b *browser) domainLogin(code int, name string) string {
	b.t.Helper()
	short, _, _ := strings.Cut(name, "@")
	return b.want(code, "POST", "login", fmt.Sprintf(`{"user":%q,"password":%q}`, name, short+" in the domain"))
}

func TestDomainLogin(t *testing.T) {
	var mu sync.Mutex
	var journal bytes.Buffer
	log.SetOutput(writer(func(b []byte) { mu.Lock(); journal.Write(b); mu.Unlock() }))
	defer log.SetOutput(os.Stderr)

	dir := t.TempDir()
	s := open(t, dir)
	ca := ldaptest.NewCA(t, "Corp CA")
	dc := company(t, ca)
	on := true
	s.Domain.Connect = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !on || addr != "dc1.corp.example.ge:636" {
			return nil, fmt.Errorf("connection refused")
		}
		return net.Dial(network, dc.Secure)
	}
	s.user(t, "root", state.Admin)
	s.user(t, "nika", state.Viewer) // the same name as in the domain, but another person for logd
	root := s.browser(t)
	root.login("root")

	// before it is on, the domain is not asked
	b := s.browser(t)
	if x := b.want(401, "GET", "me", ""); !strings.Contains(x, `"domain":false`) {
		t.Error(x)
	}
	b.domainLogin(401, "nika@corp.example.ge")
	b.domainLogin(401, "giorgi")
	if n := dc.Binds(); len(n) != 0 {
		t.Error(n)
	}

	var r ad.Report
	test := func(user, pass string) string {
		return fmt.Sprintf(`{"settings":%s,"user":%q,"password":%q}`, domainSettings(ca, nil), user, pass)
	}
	json.Unmarshal([]byte(root.want(200, "POST", "domain/test", test("giorgi", "giorgi in the domain"))), &r)
	if r.Error != nil || r.Role != state.Editor || r.Person != "giorgi@corp.example.ge" || len(r.Servers) != 1 || !r.Servers[0].Cert.Good {
		t.Fatalf("%+v", r)
	}
	b.domainLogin(401, "giorgi") // a test does not switch it on
	for _, bad := range []func(*ad.Settings){func(a *ad.Settings) { a.Groups = nil }, func(a *ad.Settings) { a.Domain = "" }, func(a *ad.Settings) { a.CA = "x" }, func(a *ad.Settings) { a.Hours = 9999 }} {
		root.want(400, "PUT", "domain", domainSettings(ca, bad))
	}
	root.want(200, "PUT", "domain", domainSettings(ca, nil))
	if x := b.want(401, "GET", "me", ""); !strings.Contains(x, `"domain":true`) {
		t.Error(x)
	}

	// everybody gets the role of the group
	who := func(b *browser) (x struct {
		User, Role, Display, Domain string
		Until                       int64
		Groups                      []string
	}) {
		t.Helper()
		json.Unmarshal([]byte(b.want(200, "GET", "me", "")), &x)
		return x
	}
	nika, giorgi, ana := s.browser(t), s.browser(t), s.browser(t)
	nika.domainLogin(200, "nika") // there is a local user nika with another password
	giorgi.domainLogin(200, "giorgi@corp.example.ge")
	ana.domainLogin(200, "ana")
	if x := who(nika); x.User != "nika@corp.example.ge" || x.Role != state.Admin || x.Display != "ნიკა გ." || x.Domain != "corp.example.ge" || time.Until(time.UnixMilli(x.Until)) < 11*time.Hour || time.Until(time.UnixMilli(x.Until)) > 12*time.Hour {
		t.Errorf("%+v", x)
	}
	if a, b := who(giorgi), who(ana); a.Role != state.Editor || b.Role != state.Viewer || b.Display != "ana" {
		t.Errorf("%+v %+v", a, b)
	}
	b.login("nika")
	if x := who(b); x.User != "nika" || x.Role != state.Viewer || x.Domain != "" {
		t.Errorf("%+v", x)
	}
	nika.want(200, "GET", "users", "")
	giorgi.want(403, "GET", "users", "")
	giorgi.want(200, "PUT", "hosts", `{"ip":"10.0.0.1","name":"core"}`)
	ana.want(403, "PUT", "hosts", `{"ip":"10.0.0.1","name":"core"}`)

	// those who cannot come in
	other := s.browser(t)
	if x := other.domainLogin(403, "luka"); !strings.Contains(x, "in none of the groups") {
		t.Error(x)
	}
	if x := other.domainLogin(403, "off"); !strings.Contains(x, "disabled") {
		t.Error(x)
	}
	other.want(401, "GET", "me", "")
	for range 3 {
		other.want(401, "POST", "login", `{"user":"ana","password":"guess"}`)
	}
	if x := other.domainLogin(429, `ana@corp.example.ge`); !strings.Contains(x, "otherwise the domain could lock it") {
		t.Error(x)
	}
	ana.want(200, "GET", "me", "") // who is in stays in

	// searches of their own; the local nika has others
	nika.want(200, "PUT", "saved", `{"name":"mine","query":"q=a"}`)
	if x := strings.TrimSpace(b.want(200, "GET", "saved", "")); x != "[]" {
		t.Error(x)
	}
	if x := nika.want(200, "GET", "saved", ""); !strings.Contains(x, `"mine"`) {
		t.Error(x)
	}
	if x := nika.want(400, "PUT", "password", `{"name":"nika@corp.example.ge","old":"x","password":"long enough 1"}`); !strings.Contains(x, "changed in Windows") {
		t.Error(x)
	}
	nika.want(400, "DELETE", "people", `{"name":"nika@corp.example.ge"}`)

	// a change of the groups works at once
	root.want(200, "PUT", "domain", domainSettings(ca, func(a *ad.Settings) { a.Groups[1].Role = state.Viewer; a.Groups = a.Groups[:2] }))
	giorgi.want(403, "PUT", "hosts", `{"ip":"10.0.0.1","name":"core"}`)
	giorgi.want(200, "GET", "hosts", "")
	ana.want(401, "GET", "me", "")
	var list struct{ People []personRow }
	json.Unmarshal([]byte(root.want(200, "GET", "users", "")), &list)
	roles := map[string]string{}
	for _, p := range list.People {
		roles[p.Name] = p.Role
	}
	if len(roles) != 3 || roles["nika@corp.example.ge"] != state.Admin || roles["giorgi@corp.example.ge"] != state.Viewer || roles["ana@corp.example.ge"] != "" {
		t.Error(roles)
	}
	// an administrator of the domain cannot lock himself out
	for _, bad := range []func(*ad.Settings){func(a *ad.Settings) { a.On = false }, func(a *ad.Settings) { a.Groups = a.Groups[1:] }, func(a *ad.Settings) { a.Domain = "other.example.ge" }, func(a *ad.Settings) { a.Groups[0].Role = state.Editor }} {
		if x := nika.want(400, "PUT", "domain", domainSettings(ca, bad)); !strings.Contains(x, "you would not be an administrator") {
			t.Error(x)
		}
	}
	nika.want(200, "PUT", "domain", domainSettings(ca, nil))

	// the domain is off: local users can come in, the others see why not
	on = false
	if x := other.domainLogin(503, "giorgi"); !strings.Contains(x, "The domain cannot be asked now") || strings.Contains(x, "dc1") {
		t.Error(x)
	}
	s.browser(t).login("nika")
	giorgi.want(200, "GET", "me", "") // nobody is thrown out
	if x := root.want(200, "GET", "status", ""); !strings.Contains(x, `"dc1.corp.example.ge","connection refused"`) {
		t.Error(x)
	}
	on = true

	// somebody who was deleted must log in again, and an old session does not come back with him
	root.want(200, "DELETE", "people", `{"name":"giorgi@corp.example.ge"}`)
	giorgi.want(401, "GET", "me", "")
	again := s.browser(t)
	again.domainLogin(200, "giorgi")
	again.want(200, "GET", "me", "")
	giorgi.want(401, "GET", "me", "")

	// a restart does not log anybody out, but the time does
	next := open(t, dir)
	u, _ := url.Parse(s.url)
	v, _ := url.Parse(next.url)
	again.url = next.url
	again.Jar.SetCookies(v, again.Jar.Cookies(u))
	again.want(200, "GET", "me", "")
	age := func(h time.Duration) {
		s.sessions.mu.Lock()
		for _, x := range s.sessions.list {
			x.Born -= h.Milliseconds()
		}
		s.sessions.mu.Unlock()
	}
	age(11 * time.Hour)
	nika.want(200, "GET", "me", "")
	age(time.Hour)
	nika.want(401, "GET", "me", "")
	b.want(200, "GET", "me", "") // a local user stays longer

	// switched off: everybody from the domain is out
	nika.domainLogin(200, "nika")
	root.want(200, "PUT", "domain", domainSettings(ca, func(a *ad.Settings) { a.On = false }))
	nika.want(401, "GET", "me", "")
	nika.domainLogin(401, "nika")
	b.want(200, "GET", "me", "")

	// the passwords are nowhere
	mu.Lock()
	text := journal.String()
	mu.Unlock()
	for _, f := range []string{"state.json", "state.json.old", "sessions.json"} {
		x, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Error(err)
		}
		text += string(x)
	}
	if strings.Contains(text, "in the domain\"") || strings.Contains(text, "giorgi in the domain") || strings.Contains(text, "guess") || strings.Contains(text, "has a password") {
		t.Error("a password was written down")
	}
	for _, want := range []string{`auth: login ip=127.0.0.1 user=nika@corp.example.ge role=admin groups=["admins"]`, `auth: failed login ip=127.0.0.1 user="ana"`, `auth: refused login ip=127.0.0.1 user="luka@corp.example.ge": in none of the groups`, `audit: user=nika@corp.example.ge ip=127.0.0.1 domain login: on=true`, `audit: user=root ip=127.0.0.1 domain login tested: domain="corp.example.ge" user="giorgi" found="giorgi@corp.example.ge" role=editor`, `auth: the domain cannot be asked: dc1.corp.example.ge cannot be reached: connection refused`} {
		if !strings.Contains(text, want) {
			t.Errorf("the journal does not have %s", want)
		}
	}
}

type writer func([]byte)

func (w writer) Write(b []byte) (int, error) { w(b); return len(b), nil }
