package web

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"logd/internal/event"
	"logd/internal/fault"
	"logd/internal/filter"
	"logd/internal/intake"
	"logd/internal/live"
	"logd/internal/notify"
	"logd/internal/queue"
	"logd/internal/state"
	"logd/internal/store"
	"logd/internal/watch"
)

type site struct {
	*Server
	url string
	dir string
}

// open starts the web interface without a database.
func open(t *testing.T, dir string) *site {
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(filepath.Join(dir, "queue"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	w := &store.Writer{DB: store.NewDB("http://127.0.0.1:1", "", "", "logd", ""), Q: q, Place: func(*event.Event) store.Place { return store.Place{} }, Look: func() {}}
	w.Start()
	t.Cleanup(w.Close)
	s := &Server{Hub: live.New(), State: st, Intake: &intake.Server{}, Writer: w, Loc: time.UTC, Rate: func() int64 { return 0 }, Started: time.Now()}
	s.Keeper = &store.Keeper{W: w, Rules: func() []store.Rule { return st.Get().Rules }, Loc: time.UTC}
	s.Faults, s.Notify = fault.NewTracker(), notify.New()
	s.Alerts = watch.NewEngine(watch.World{Settings: func() watch.Settings { return st.Get().Watch }, Sources: s.Hub.Known, Health: func() watch.Health { return watch.Health{} }}, time.Now())
	st.OnChange = func(d *state.Data) { s.Faults.SetExceptions(d.Exceptions) }
	s.Notify.Words, s.Notify.Numbers = Words, func() map[string]string { return nil }
	h, err := s.Handler(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &site{s, srv.URL, dir}
}

func (s *site) user(t *testing.T, name, role string) {
	t.Helper()
	if err := s.State.Update(func(d *state.Data) error { return d.SetPassword(name, role, name+" has a password") }); err != nil {
		t.Fatal(err)
	}
}

type browser struct {
	http.Client
	t   *testing.T
	url string
	h   http.Header
}

func (s *site) browser(t *testing.T) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{Client: http.Client{Jar: jar}, t: t, url: s.url, h: http.Header{"Content-Type": {"application/json"}}}
}

func (b *browser) call(method, path, body string) (int, string) {
	b.t.Helper()
	q, _ := http.NewRequest(method, b.url+"/api/"+path, strings.NewReader(body))
	q.Header = b.h.Clone()
	r, err := b.Do(q)
	if err != nil {
		b.t.Fatal(err)
	}
	defer r.Body.Close()
	x, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(x)
}

func (b *browser) want(code int, method, path, body string) string {
	b.t.Helper()
	got, text := b.call(method, path, body)
	if got != code {
		b.t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, got, text, code)
	}
	return text
}

func (b *browser) login(name string) {
	b.t.Helper()
	b.want(200, "POST", "login", fmt.Sprintf(`{"user":%q,"password":%q}`, name, name+" has a password"))
}

func TestLoginNeeded(t *testing.T) {
	s := open(t, t.TempDir())
	b := s.browser(t)
	if x := b.want(401, "GET", "me", ""); !strings.Contains(x, `"setup":true`) {
		t.Fatal(x) // the page explains how to create the first user
	}
	s.user(t, "ana", state.Admin)
	for r := range s.routes() {
		m, p, _ := strings.Cut(r, " /api/")
		if x := b.want(401, m, p, "{}"); strings.Contains(x, `"setup":true`) {
			t.Fatal(x)
		}
	}
	b.want(404, "GET", "nothing", "")
	b.want(401, "POST", "login", `{"user":"ana","password":"ANA has a password"}`)
	b.want(401, "POST", "login", `{"user":"nobody","password":"ana has a password"}`)
	b.want(400, "POST", "login", `{"user":`)
	b.want(401, "GET", "me", "")
	b.want(200, "POST", "login", `{"user":"ANA","password":"ana has a password"}`) // names ignore the case, but the password does not
}

func TestRoles(t *testing.T) {
	s := open(t, t.TempDir())
	for _, r := range []string{state.Admin, state.Editor, state.Viewer} {
		s.user(t, r, r)
	}
	rules := `{"rules":[{"id":1,"hot":1,"unit":"d","archive":0}]}`
	host := `{"ip":"10.0.0.1","name":"core"}`
	tested := map[string]bool{"GET /api/live": true} // it does not end, the test of the stream has it
	// 503: allowed, but these tests have no database
	for _, x := range []struct {
		do                    string
		body                  string
		admin, editor, viewer int
	}{
		{"GET me", "", 200, 200, 200},
		{"GET status", "", 200, 200, 200},
		{"GET hosts", "", 200, 200, 200},
		{"GET retention", "", 200, 200, 200},
		{"GET older?before=5", "", 503, 503, 503},
		{"GET search", "", 503, 503, 503},
		{"GET rows?from=1&to=9&ts=5&id=7&edge=0", "", 503, 503, 503},
		{"GET near?id=7&ts=5&host=10.0.0.1", "", 503, 503, 503},
		{"GET export?format=csv", "", 503, 503, 503},
		{"GET search?re=1&q=(", "", 400, 400, 400},
		{"GET rows", "", 400, 400, 400},
		{"GET near", "", 400, 400, 400},
		{"PUT saved", `{"name":"errors","query":"lv=45"}`, 200, 200, 200},
		{"GET saved", "", 200, 200, 200},
		{"PUT hosts", host, 200, 200, 403},
		{"PUT groups", `{"groups":[{"no":1,"name":"Linux"}]}`, 200, 200, 403},
		{"POST groups/move", `{"ips":["10.0.0.1"],"group":1}`, 200, 200, 403},
		{"POST retention/preview", rules, 503, 503, 403},
		{"PUT retention", rules, 503, 503, 403},
		{"GET users", "", 200, 403, 403},
		{"POST users", `{"name":"x","password":"long enough 1","role":"viewer"}`, 200, 403, 403},
		{"PUT users", `{"name":"x","role":"editor"}`, 200, 403, 403},
		{"PUT password", `{"name":"x","password":"long enough 2"}`, 200, 403, 403},
		{"DELETE users", `{"name":"x"}`, 200, 403, 403},
		{"GET errors", "", 503, 503, 503},
		{"GET error?id=5", "", 503, 503, 503},
		{"GET error?id=x", "", 400, 400, 400},
		{"GET exceptions", "", 200, 200, 200},
		{"POST exceptions", `{"text":"refused"}`, 200, 200, 403},
		{"DELETE exceptions", `{"no":1}`, 200, 200, 403},
		{"GET alerts", "", 200, 200, 200},
		{"GET watch", "", 200, 200, 200},
		{"PUT watch", `{"errors":{"on":true,"min":5,"times":2},"silent":{"on":true,"minutes":5},"disk":{"on":true,"free":5}}`, 200, 200, 403},
		{"POST watch/skip", `{"host":"10.0.0.7","app":"x"}`, 200, 200, 403},
		{"GET notify", "", 200, 403, 403},
		{"PUT notify", `{"lang":"ka"}`, 200, 403, 403},
		{"POST notify/test", `{"channel":"mail","settings":{}}`, 400, 403, 403},
		{"POST notify/chats", `{}`, 400, 403, 403},
		{"GET domain", "", 200, 403, 403},
		{"PUT domain", `{"domain":"corp.example.ge","security":"tls","hours":12}`, 200, 403, 403},
		{"POST domain/test", `{"settings":{}}`, 400, 403, 403},
		{"DELETE people", `{"name":"x@corp.example.ge"}`, 400, 403, 403},
		{"DELETE saved", `{"name":"errors"}`, 200, 200, 200},
	} {
		m, p, _ := strings.Cut(x.do, " ")
		path, _, _ := strings.Cut(p, "?")
		tested[m+" /api/"+path] = true
		for role, code := range map[string]int{state.Admin: x.admin, state.Editor: x.editor, state.Viewer: x.viewer} {
			b := s.cached(t, role)
			b.want(code, m, p, x.body)
		}
	}
	for r := range s.routes() {
		if !tested[r] {
			t.Errorf("nobody has tested who may do %s", r)
		}
	}
	if s.State.Get().Hosts["10.0.0.1"].Name != "core" || s.State.Get().User("x") != nil || s.State.Get().Rules[0].Hot != 7 {
		t.Fatalf("%+v", s.State.Get())
	}
}

func TestGroups(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Editor)
	b := s.browser(t)
	b.login("ana")
	type list struct {
		Look   string
		Groups []state.Group
		Hosts  []struct {
			IP, Name string
			Group    int
		}
	}
	get := func() (l list) {
		t.Helper()
		if err := json.Unmarshal([]byte(b.want(200, "GET", "hosts", "")), &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	if l := get(); fmt.Sprint(l.Groups) != "[{1 Linux} {2 Windows} {3 Network}]" || len(l.Hosts) != 0 {
		t.Fatalf("%+v", l)
	}
	seen := map[string]bool{get().Look: true}
	fresh := func() {
		t.Helper()
		if x := get().Look; seen[x] {
			t.Error("the pages do not notice the change")
		} else {
			seen[x] = true
		}
	}
	b.want(200, "PUT", "hosts", `{"ip":"10.0.0.1","name":"core","app":"cisco","silent":"30","group":3}`)
	fresh()
	b.want(200, "PUT", "hosts", `{"ip":"10.0.0.1","name":"core2","app":"cisco","silent":"30"}`) // a page of the last version does not know the group
	fresh()
	b.want(200, "POST", "groups/move", `{"ips":["10.0.0.2","10.0.0.3"],"group":1}`)
	fresh()
	if l := get(); fmt.Sprint(l.Hosts) != "[{10.0.0.1 core2 3} {10.0.0.2  1} {10.0.0.3  1}]" {
		t.Fatalf("%+v", l.Hosts)
	}
	b.want(400, "POST", "groups/move", `{"ips":["10.0.0.2"],"group":9}`)
	b.want(400, "POST", "groups/move", `{"ips":["10.0.0.2","x"],"group":2}`)
	b.want(400, "PUT", "hosts", `{"ip":"10.0.0.1","group":-1}`)
	for _, bad := range []string{`[{"no":1,"name":" "}]`, `[{"name":"a"},{"name":"A "}]`, `[{"name":"Other"}]`, `[{"no":9,"name":"x"}]`, `[{"no":1,"name":"a"},{"no":1,"name":"b"}]`, `[{"name":"` + strings.Repeat("ა", 41) + `"}]`} {
		b.want(400, "PUT", "groups", `{"groups":`+bad+`}`)
	}
	// new order, another name, one is new, Windows is gone
	b.want(200, "PUT", "groups", `{"groups":[{"no":3,"name":"ქსელი"},{"no":1,"name":"Linux"},{"name":"Databases"}]}`)
	fresh()
	if l := get(); fmt.Sprint(l.Groups) != "[{3 ქსელი} {1 Linux} {4 Databases}]" || l.Hosts[1].Group != 1 {
		t.Fatalf("%+v", l)
	}
	b.want(200, "POST", "groups/move", `{"ips":["10.0.0.3"],"group":0}`) // nothing special is left of it
	b.want(200, "PUT", "groups", `{"groups":[{"no":1,"name":"Linux"}]}`)
	if d := s.State.Get(); len(d.Hosts) != 2 || d.Hosts["10.0.0.1"] != (state.Host{Name: "core2", App: "cisco", Silent: "30"}) || d.Hosts["10.0.0.2"].Group != 1 || fmt.Sprint(s.State.Grouped()) != "map[10.0.0.2:1]" {
		t.Fatalf("%+v", d)
	}
	b.want(200, "PUT", "groups", `{"groups":[{"no":1,"name":"Linux"},{"name":"X"}]}`)
	if l := get().Groups; l[1].No != 5 { // the numbers of Network and Databases never come again
		t.Errorf("%+v", l)
	}
	// an own alert would never come again without its group
	b.want(200, "PUT", "watch", `{"errors":{"on":true,"min":5,"times":2},"silent":{"on":true,"minutes":5},"disk":{"on":true,"free":5},"texts":[{"name":"Errors of Linux","query":"src=%401&lv=45","count":1,"minutes":5}]}`)
	if x := b.want(400, "PUT", "groups", `{"groups":[]}`); !strings.Contains(x, "The alert Errors of Linux is about the group Linux") {
		t.Error(x)
	}
	b.want(200, "PUT", "groups", `{"groups":[{"no":1,"name":"Unix"}]}`)
}

// The live page of a group follows when a server gets into the group.
func TestLiveGroup(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Editor)
	b := s.browser(t)
	b.login("ana")
	send := func(host, msg string) {
		s.Hub.Publish([]*event.Event{{ID: event.NextIDs(1), Host: host, App: "x", Msg: msg, Level: event.Info}})
	}
	b.want(200, "POST", "groups/move", `{"ips":["10.0.0.1"],"group":1}`)
	next, end := b.stream("src=%401")
	defer end()
	next("hello")
	send("10.0.0.1", "first")
	send("10.0.0.2", "not in the group")
	if x := next("log"); !strings.Contains(x, "first") && !strings.Contains(next("log"), "first") {
		t.Fatal(x)
	}
	b.want(200, "POST", "groups/move", `{"ips":["10.0.0.2"],"group":1}`)
	send("10.0.0.2", "second")
	if x := next("log"); !strings.Contains(x, "second") || strings.Contains(x, "not in") {
		t.Fatal(x)
	}
}

func TestExceptions(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Editor)
	b := s.browser(t)
	b.login("ana")
	now := time.Now().UnixMilli()
	send := func(host, msg string) fault.ID {
		e := &event.Event{Host: host, App: "pay", Msg: msg, Level: event.Error, TS: now, Recv: now}
		s.Faults.Take([]*event.Event{e})
		return fault.ID(e.Fault)
	}
	id := send("10.0.0.1", "gateway did not answer in 15 ms")
	if x := b.want(200, "GET", "error?brief=1&id="+id.String(), ""); !strings.Contains(x, "gateway did not answer in … ms") {
		t.Error(x)
	}
	for _, bad := range []string{`{}`, `{"text":" "}`, `{"text":"a(","regex":true}`, `{"kind":"00000000000000ff"}`, `{"kind":"xyz"}`, `{"text":"x","hours":-1}`, `{"kind":"` + id.String() + `","text":"x"}`} {
		b.want(400, "POST", "exceptions", bad)
	}
	b.want(200, "POST", "exceptions", `{"kind":"`+id.String()+`","host":"10.0.0.1","note":"known since May","hours":24}`)
	b.want(200, "POST", "exceptions", `{"kind":"`+id.String()+`","host":"10.0.0.1","note":"known since June"}`) // the same one
	b.want(200, "POST", "exceptions", `{"text":"refused","app":"pay"}`)
	send("10.0.0.1", "gateway did not answer in 99 ms")
	send("10.0.0.2", "gateway did not answer in 99 ms")
	if x := send("10.0.0.2", "connection refused"); x != 0 {
		t.Error(x)
	}
	var l []struct {
		No                          int
		Kind, Title, Text, Note, By string
		Until                       int64
		Hits                        fault.Hits
	}
	json.Unmarshal([]byte(b.want(200, "GET", "exceptions", "")), &l)
	if len(l) != 2 || l[0].Title != "gateway did not answer in … ms" || l[0].Note != "known since June" || l[0].Until != 0 || l[0].By != "ana" || l[0].Hits.N != 1 || l[1].Text != "refused" || l[1].Hits.N != 1 {
		t.Fatalf("%+v", l)
	}
	if r := s.Faults.Recent(time.UnixMilli(now)); len(r) != 2 || r[0].N != 1 || r[1].N != 1 {
		t.Errorf("%+v", r)
	}
	b.want(200, "DELETE", "exceptions", fmt.Sprintf(`{"no":%d}`, l[0].No))
	if send("10.0.0.1", "gateway did not answer in 99 ms"); s.Faults.Quiet(id, "10.0.0.1", "pay", now) {
		t.Error("the exception is still there")
	}
}

// The secrets never leave the server, not even with the message of an error.
func TestSecrets(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "root", state.Admin)
	b := s.browser(t)
	b.login("root")
	const token = "123456789:AAEhBOweik6ad9rQXVEuVcPGOeTTVaVhWK8"
	mail := func(host, pass string) string {
		return fmt.Sprintf(`"mail":{"on":true,"host":%q,"port":25,"security":"none","user":"logd","pass":%q,"from":"logd@example.ge","to":["a@example.ge"]}`, host, pass)
	}
	x := b.want(200, "PUT", "notify", `{"lang":"en","base":"https://10.0.0.5:8443",`+mail("mail.example.ge", "very secret")+`,"telegram":{"on":true,"token":"`+token+`","chats":["-1001"]}}`)
	x += b.want(200, "GET", "notify", "")
	x += b.want(200, "PUT", "notify", `{"lang":"ka",`+mail("mail.example.ge", "")+`}`) // an empty one keeps the old one
	x += b.want(400, "POST", "notify/test", `{"channel":"telegram","settings":{"telegram":{"chats":["-1001"],"proxy":"http://127.0.0.1:1"}}}`)
	x += b.want(400, "POST", "notify/chats", `{"proxy":"http://127.0.0.1:1"}`)
	x += b.want(200, "GET", "status", "")
	if strings.Contains(x, "secret") || strings.Contains(x, token) || !strings.Contains(x, `"has_pass":true`) || !strings.Contains(x, `"has_token":true`) {
		t.Error(x)
	}
	if n := s.State.Get().Notify; n.Mail.Pass != "very secret" || n.Telegram.Token != token || n.Lang != "ka" || n.Telegram.Chats[0] != "-1001" {
		t.Errorf("%+v", n)
	}
	b.want(200, "PUT", "notify", `{`+mail("other.example.ge", "")+`}`) // another server must not get the old password
	if n := s.State.Get().Notify; n.Mail.Pass != "" {
		t.Errorf("%+v", n)
	}
	for _, bad := range []string{`{"lang":"xx"}`, `{"base":"javascript:alert(1)"}`, `{` + mail("a b", "") + `}`, `{"mail":{"on":true,"host":"x","port":25,"security":"none","from":"a@b.ge\r\nBcc: x@y.ge","to":["a@b.ge"]}}`, `{"zabbix":{"on":true,"server":"","host":"logd"}}`, `{"zabbix":{"on":true,"server":"a:b:c","host":"logd"}}`,
		`{"telegram":{"on":true,"chats":[]}}`, `{"telegram":{"on":true,"chats":["x y"]}}`, `{"telegram":{"proxy":"ftp://x"}}`} {
		b.want(400, "PUT", "notify", bad)
	}
}

func TestSkip(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Editor)
	b := s.browser(t)
	b.login("ana")
	b.want(200, "PUT", "hosts", `{"ip":"10.0.0.1","name":"core","silent":"30"}`)
	b.want(400, "PUT", "hosts", `{"ip":"10.0.0.1","name":"core","silent":"1"}`)
	b.want(400, "PUT", "hosts", `{"ip":"10.0.0.1","name":"core","silent":"x"}`)
	b.want(200, "POST", "watch/skip", `{"host":"10.0.0.1"}`)
	b.want(200, "POST", "watch/skip", `{"host":"10.0.0.2","app":"nginx"}`)
	b.want(200, "POST", "watch/skip", `{"host":"10.0.0.2","app":"nginx"}`)
	b.want(200, "POST", "watch/skip", `{"host":"10.0.0.3"}`)
	if d := s.State.Get(); d.Hosts["10.0.0.1"] != (state.Host{Name: "core", Silent: "off"}) || d.Hosts["10.0.0.3"].Silent != "off" || len(d.Watch.Silent.Skip) != 1 {
		t.Errorf("%+v", d)
	}
	b.want(200, "POST", "watch/skip", `{"host":"10.0.0.1","on":true}`)
	b.want(200, "POST", "watch/skip", `{"host":"10.0.0.2","app":"nginx","on":true}`)
	b.want(200, "POST", "watch/skip", `{"host":"10.0.0.3","on":true}`)
	if d := s.State.Get(); d.Hosts["10.0.0.1"] != (state.Host{Name: "core"}) || len(d.Hosts) != 1 || len(d.Watch.Silent.Skip) != 0 {
		t.Errorf("%+v", d)
	}
	// own alerts keep their numbers, so that an open alert knows its rule
	set := `{"errors":{"on":true,"min":5,"times":2},"silent":{"on":true,"minutes":5},"disk":{"on":true,"free":5},"texts":[%s]}`
	b.want(200, "PUT", "watch", fmt.Sprintf(set, `{"name":"a","query":"q=x","count":1,"minutes":5},{"name":"b","query":"q=y","count":1,"minutes":5}`))
	b.want(200, "PUT", "watch", fmt.Sprintf(set, `{"no":2,"name":"b2","query":"q=y","count":1,"minutes":5},{"name":"c","query":"q=z","count":1,"minutes":5}`))
	if l := s.State.Get().Watch.Texts; len(l) != 2 || l[0].No != 2 || l[0].Name != "b2" || l[1].No != 3 {
		t.Errorf("%+v", l)
	}
	b.want(400, "PUT", "watch", fmt.Sprintf(set, `{"name":"a","query":"q=(&re=1","count":1,"minutes":5}`))
}

// Everybody has a list of searches of their own.
func TestSaved(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Viewer)
	s.user(t, "gio", state.Viewer)
	ana, gio := s.browser(t), s.browser(t)
	ana.login("ana")
	gio.login("gio")
	ana.want(200, "PUT", "saved", `{"name":" Payments ","query":"q=payment&last=3600000"}`)
	ana.want(200, "PUT", "saved", `{"name":"Errors","query":"lv=45"}`)
	ana.want(200, "PUT", "saved", `{"name":"Payments","query":"q=payment"}`) // the same name replaces it
	for _, bad := range []string{`{"name":" ","query":"x"}`, `{"name":"` + strings.Repeat("ა", 81) + `","query":"x"}`, `{"name":"a\u0007b","query":"x"}`, `{"name":"x","query":"` + strings.Repeat("x", 8001) + `"}`} {
		ana.want(400, "PUT", "saved", bad)
	}
	if x := strings.TrimSpace(ana.want(200, "GET", "saved", "")); x != `[{"name":"Errors","query":"lv=45"},{"name":"Payments","query":"q=payment"}]` {
		t.Error(x)
	}
	if x := strings.TrimSpace(gio.want(200, "GET", "saved", "")); x != `[]` {
		t.Error(x)
	}
	gio.want(200, "DELETE", "saved", `{"name":"Errors"}`)
	ana.want(200, "DELETE", "saved", `{"name":"Payments"}`)
	if x := strings.TrimSpace(ana.want(200, "GET", "saved", "")); x != `[{"name":"Errors","query":"lv=45"}]` {
		t.Error(x)
	}
	for i := range 99 {
		ana.want(200, "PUT", "saved", fmt.Sprintf(`{"name":"n%d","query":""}`, i))
	}
	ana.want(400, "PUT", "saved", `{"name":"one more","query":""}`)
	if err := s.State.Update(func(d *state.Data) error { return d.DeleteUser("ana") }); err != nil {
		t.Fatal(err)
	}
	if l := s.State.Get().Saved["ana"]; l != nil {
		t.Error(l) // a new user with this name must not find them
	}
}

var logged = map[string]*browser{}

func (s *site) cached(t *testing.T, name string) *browser {
	if b := logged[s.url+name]; b != nil {
		b.t = t
		return b
	}
	b := s.browser(t)
	b.login(name)
	logged[s.url+name] = b
	return b
}

// A change of the role, of the password or a deleted user counts at once, without a new login.
func TestSessionsEnd(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	s.user(t, "root", state.Admin)
	s.user(t, "gia", state.Editor)
	admin, a, b := s.browser(t), s.browser(t), s.browser(t)
	admin.login("root")
	a.login("gia")
	b.login("gia")
	a.want(200, "PUT", "hosts", `{"ip":"10.0.0.1","name":"x"}`)
	admin.want(200, "PUT", "users", `{"name":"gia","role":"viewer"}`)
	a.want(403, "PUT", "hosts", `{"ip":"10.0.0.1","name":"y"}`)

	a.want(400, "PUT", "password", `{"name":"gia","old":"wrong","password":"another password"}`)
	a.want(400, "PUT", "password", `{"name":"gia","old":"gia has a password","password":"short"}`)
	a.want(200, "PUT", "password", `{"name":"gia","old":"gia has a password","password":"another password"}`)
	a.want(200, "GET", "me", "")
	b.want(401, "GET", "me", "") // the other browser has to log in again

	// a restart of the program does not log anybody out
	r := open(t, dir)
	a.url = r.url
	u, _ := url.Parse(s.url)
	v, _ := url.Parse(r.url)
	a.Jar.SetCookies(v, a.Jar.Cookies(u))
	a.want(200, "GET", "me", "")

	admin.want(400, "DELETE", "users", `{"name":"root"}`)
	admin.want(200, "DELETE", "users", `{"name":"gia"}`)
	a.url = s.url
	a.want(401, "GET", "me", "")
	admin.want(200, "POST", "logout", "{}")
	admin.want(401, "GET", "me", "")
}

func TestGuessing(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Viewer)
	b := s.browser(t)
	for range 5 {
		b.want(401, "POST", "login", `{"user":"ana","password":"guess"}`)
	}
	b.want(429, "POST", "login", `{"user":"ana","password":"ana has a password"}`)
	var l limiter
	last := time.Duration(0)
	for i := range 20 {
		l.failed("x")
		d := l.wait("x")
		if i < 4 && d > 0 || i >= 4 && d < last-time.Second || d > 15*time.Minute {
			t.Fatal(i, d)
		}
		last = d
	}
	if group("2001:db8::1") != group("2001:db8::ffff") || group("2001:db8::1") == group("2001:db8:0:1::1") || group("10.0.0.1") == group("10.0.0.2") || group("::ffff:10.0.0.1") == group("::ffff:10.0.0.2") {
		t.Fatal("groups of addresses")
	}
}

// Another site must not be able to change something with the login of our user.
func TestOtherSite(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Admin)
	b := s.browser(t)
	b.login("ana")
	body := `{"ip":"10.0.0.1","name":"x"}`
	own, _ := url.Parse(s.url)
	for _, x := range []struct {
		name, value string
		code        int
	}{
		{"Sec-Fetch-Site", "cross-site", 403}, {"Sec-Fetch-Site", "same-site", 403}, {"Sec-Fetch-Site", "same-origin", 200},
		{"Origin", "https://evil.example", 403}, {"Origin", "null", 403}, {"Origin", "http://" + own.Host, 200}, {"Content-Type", "text/plain", 400},
	} {
		b.h = http.Header{"Content-Type": {"application/json"}}
		b.h.Set(x.name, x.value)
		b.want(x.code, "PUT", "hosts", body)
	}
	b.h = http.Header{"Content-Type": {"application/json"}}
	q, _ := http.NewRequest("POST", s.url+"/api/login", strings.NewReader(`{"user":"ana","password":"ana has a password"}`))
	q.Header = b.h
	r, err := http.DefaultClient.Do(q)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	c := r.Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Secure != s.Secure || c.Path != "/" || len(c.Value) < 40 {
		t.Fatalf("%+v", c)
	}
}

func TestFiles(t *testing.T) {
	s := open(t, t.TempDir())
	get := func(p string, h http.Header) *http.Response {
		q, _ := http.NewRequest("GET", s.url+p, nil)
		for k, v := range h {
			q.Header[k] = v
		}
		r, err := http.DefaultTransport.RoundTrip(q)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Body.Close() })
		return r
	}
	for p, code := range map[string]int{"/": 200, "/app.css": 200, "/js/main.js": 200, "/fonts/firago-Regular.woff2": 200, "/js/": 404, "/fonts": 404, "/../web.go": 404, "/state.json": 404, "/static/index.html": 404} {
		r := get(p, nil)
		if r.StatusCode != code && !(code == 404 && r.StatusCode/100 == 3) {
			t.Errorf("%s: %d", p, r.StatusCode)
		}
		if h := r.Header; !strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") || strings.Contains(h.Get("Content-Security-Policy"), "unsafe") || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", p, h)
		}
	}
	if r := get("/js/main.js", http.Header{"If-None-Match": {get("/js/main.js", nil).Header.Get("ETag")}}); r.StatusCode != 304 {
		t.Errorf("not from the cache: %d", r.StatusCode)
	}
}

// stream reads one live connection and returns its messages.
func (b *browser) stream(params string) (next func(name string) string, end func()) {
	b.t.Helper()
	r, err := b.Get(b.url + "/api/live?" + params)
	if err != nil {
		b.t.Fatal(err)
	}
	if r.StatusCode != 200 || r.Header.Get("Content-Type") != "text/event-stream" {
		b.t.Fatal(r.Status)
	}
	in := make(chan [2]string, 100)
	go func() {
		defer close(in)
		var name string
		sc := bufio.NewScanner(r.Body)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				name = v
			} else if v, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				in <- [2]string{name, v}
			}
		}
	}()
	return func(name string) string {
		b.t.Helper()
		for {
			select {
			case m, ok := <-in:
				if !ok {
					return "closed"
				}
				if m[0] == name {
					return m[1]
				}
			case <-time.After(3 * time.Second):
				b.t.Fatalf("no %q", name)
			}
		}
	}, func() { r.Body.Close() }
}

func ev(app string, l event.Level, msg string) []*event.Event {
	now := time.Now().UnixMilli()
	return []*event.Event{{ID: event.NextIDs(1), Recv: now, TS: now, Host: "10.0.0.1", App: app, Level: l, Msg: msg}}
}

func TestStream(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Viewer)
	b := s.browser(t)
	b.login("ana")
	s.Hub.Publish(ev("a", event.Info, "before"))
	next, end := b.stream("src=" + url.QueryEscape("10.0.0.1|a") + "&src=" + url.QueryEscape("10.0.0.1|c") + "&lv=234&x=noise&q=" + url.QueryEscape("one|two|before"))
	defer end()
	if x := next("log"); !strings.Contains(x, `"before"`) || strings.Count(x, "10.0.0.1") != 1 {
		t.Fatal(x)
	}
	s.Hub.Publish(ev("b", event.Info, "one of another application"))
	s.Hub.Publish(ev("a", event.Debug, "one of another level"))
	s.Hub.Publish(ev("a", event.Info, "one with noise"))
	s.Hub.Publish(ev("a", event.Info, "three"))
	s.Hub.Publish(ev("c", event.Error, "TWO \"quoted\"\nlines"))
	x := next("log")
	var d struct {
		B [][]any
		D int
	}
	if err := json.Unmarshal([]byte(x), &d); err != nil || len(d.B) != 1 || d.B[0][3] != "c" || d.B[0][8] != "TWO \"quoted\"\nlines" {
		t.Fatal(x, err)
	}
	s.Hub.Tick(time.Now(), `"r":7,"db":true`)
	if x := next("tick"); !strings.Contains(x, `"r":7`) || !strings.Contains(x, `["10.0.0.1","c",2,2]`) {
		t.Fatal(x)
	}
	if n := s.Hub.Watchers(); n != 1 {
		t.Fatal(n)
	}
	end()
	for range 100 {
		if s.Hub.Watchers() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := s.Hub.Watchers(); n != 0 {
		t.Fatal("the watcher of a closed page is still there")
	}
	bad, end2 := b.stream("re=1&q=" + url.QueryEscape("a(b"))
	defer end2()
	if x := bad("bad"); !strings.Contains(x, "missing closing )") {
		t.Fatal(x)
	}
}

func TestReadFilter(t *testing.T) {
	f, err := filter.Read(url.Values{"src": {`10.0.0.1|a'b`, `h|x|y`, "10.0.0.7", "@3", "@x", ""}, "lv": {"45"}, "fac": {"0"}, "q": {`O'Neil | \d`}, "x": {"'; DROP"}})
	if err != nil || len(f.Sources) != 2 || !f.Sources[[2]string{"h", "x|y"}] || len(f.Hosts) != 1 || !f.Hosts["10.0.0.7"] || len(f.Groups) != 2 || !f.Groups[3] || !f.Groups[-1] || f.Levels != 48 || f.Facility != 1 || len(f.Want) != 2 || len(f.Unwanted) != 1 {
		t.Fatalf("%+v %v", f, err)
	}
	if f, _ := filter.Read(url.Values{"lv": {"012345"}}); f.Levels != 0 || f.Facility != 0 {
		t.Fatalf("%+v", f)
	}
}

// Programs read "error" in English, the page translates "say".
func TestAnswerTexts(t *testing.T) {
	s := open(t, t.TempDir())
	s.user(t, "ana", state.Admin)
	b := s.browser(t)
	b.login("ana")
	var d struct {
		Error string
		Say   struct {
			F string
			A []any
		}
	}
	json.Unmarshal([]byte(b.want(400, "POST", "users", `{"name":"gia","password":"short","role":"viewer"}`)), &d)
	if d.Error != "The password needs at least 10 characters" || d.Say.F != "The password needs at least {0} characters" || len(d.Say.A) != 1 {
		t.Errorf("%+v", d)
	}
	b.want(200, "PUT", "hosts", `{"ip":"10.0.0.1","name":"Room 5, switch 2","app":"cisco"}`)
	for _, bad := range []string{`{"ip":"x","name":"a"}`, `{"ip":"10.0.0.1","name":"a\nb"}`, `{"ip":"10.0.0.1","app":"a|b"}`} {
		b.want(400, "PUT", "hosts", bad)
	}
	var st struct {
		Alive bool                `json:"db_alive"`
		Error struct{ F string }  `json:"db_error"`
		Early *struct{ F string } `json:"early"`
	}
	json.Unmarshal([]byte(b.want(200, "GET", "status", "")), &st)
	if st.Alive || st.Error.F == "" || st.Early != nil {
		t.Errorf("%+v", st)
	}
}
