package notify

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"logd/internal/say"
	"logd/internal/watch"
)

/* ---------- a mail server ---------- */

type smtpServer struct {
	addr  string
	auth  string // PLAIN LOGIN, LOGIN or nothing
	tls   *tls.Config
	first bool // TLS from the beginning
	start bool // STARTTLS

	mu   sync.Mutex
	got  []string // messages
	to   []string
	user string
	safe bool
}

func certificateFor(t *testing.T, name string) *tls.Config {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

func (s *smtpServer) run(t *testing.T) *smtpServer {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s.addr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if s.first {
				c = tls.Server(c, s.tls)
			}
			go s.serve(c, s.first)
		}
	}()
	return s
}

func (s *smtpServer) serve(c net.Conn, safe bool) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(l string) { io.WriteString(c, l+"\r\n") }
	line := func() string { x, _ := r.ReadString('\n'); return strings.TrimRight(x, "\r\n") }
	decode := func(x string) string { b, _ := base64.StdEncoding.DecodeString(x); return string(b) }
	say("220 test")
	for {
		l := line()
		switch word, _, _ := strings.Cut(l, " "); strings.ToUpper(word) {
		case "":
			return
		case "EHLO":
			say("250-mail.example.ge")
			if s.start && !safe {
				say("250-STARTTLS")
			}
			if s.auth != "" && (safe || !s.start) {
				say("250-AUTH " + s.auth)
			}
			say("250 8BITMIME")
		case "STARTTLS":
			say("220 go")
			t := tls.Server(c, s.tls)
			if t.Handshake() != nil {
				return
			}
			c, r, safe = t, bufio.NewReader(t), true
		case "AUTH":
			f := strings.Fields(l)
			user, pass := "", ""
			if f[1] == "PLAIN" {
				p := strings.Split(decode(f[2]), "\x00")
				user, pass = p[1], p[2]
			} else {
				say("334 VXNlcm5hbWU6")
				user = decode(line())
				say("334 UGFzc3dvcmQ6")
				pass = decode(line())
			}
			if pass != "geheim" {
				say("535 5.7.8 Authentication failed")
				continue
			}
			s.mu.Lock()
			s.user = user
			s.mu.Unlock()
			say("235 ok")
		case "MAIL":
			say("250 ok")
		case "RCPT":
			if strings.Contains(l, "nobody") {
				say("550 5.1.1 No such user")
				continue
			}
			s.mu.Lock()
			s.to = append(s.to, l)
			s.mu.Unlock()
			say("250 ok")
		case "DATA":
			say("354 go")
			var b strings.Builder
			for {
				x := line()
				if x == "." {
					break
				}
				b.WriteString(x + "\n")
			}
			s.mu.Lock()
			s.got, s.safe = append(s.got, b.String()), safe
			s.mu.Unlock()
			say("250 ok")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("502 what")
		}
	}
}

func open(t *testing.T, raw string) (subject, body string, h mail.Header) {
	t.Helper()
	m, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, m.Body))
	if err != nil {
		t.Fatal(err)
	}
	subject = m.Header.Get("Subject")
	if x, err := new(mime.WordDecoder).DecodeHeader(subject); err == nil {
		subject = x
	}
	return subject, strings.ReplaceAll(string(b), "\r\n", "\n"), m.Header
}

func TestMail(t *testing.T) {
	cert := certificateFor(t, "127.0.0.1")
	for _, c := range []struct {
		name     string
		server   *smtpServer
		security string
		user     string
		pass     string
		trust    bool
		to       string
		err      string // a part of it
		safe     bool
	}{
		{name: "simple", security: "none", to: "a@example.ge"},
		{name: "plain", server: &smtpServer{auth: "PLAIN LOGIN"}, security: "none", user: "logd", pass: "geheim", to: "a@example.ge"},
		{name: "exchange", server: &smtpServer{auth: "NTLM LOGIN", start: true, tls: cert}, security: "starttls", user: "logd", pass: "geheim", trust: true, to: "a@example.ge", safe: true},
		{name: "tls", server: &smtpServer{auth: "PLAIN", first: true, tls: cert}, security: "tls", user: "logd", pass: "geheim", trust: true, to: "a@example.ge", safe: true},
		{name: "certificate", server: &smtpServer{first: true, tls: cert}, security: "tls", to: "a@example.ge", err: "is not trusted"},
		{name: "certificate later", server: &smtpServer{start: true, tls: cert}, security: "starttls", to: "a@example.ge", err: "is not trusted"},
		{name: "no starttls", security: "starttls", to: "a@example.ge", err: "STARTTLS"},
		{name: "wrong password", server: &smtpServer{auth: "LOGIN"}, security: "none", user: "logd", pass: "x", to: "a@example.ge", err: "535"},
		{name: "no login", security: "none", user: "logd", pass: "x", to: "a@example.ge", err: "does not accept a user"},
		{name: "unknown", security: "none", to: "nobody@example.ge", err: "nobody@example.ge: 550"},
	} {
		srv := c.server
		if srv == nil {
			srv = &smtpServer{}
		}
		srv.run(t)
		host, port, _ := net.SplitHostPort(srv.addr)
		m := Mail{On: true, Host: host, Security: c.security, Trust: c.trust, User: c.user, Pass: c.pass, From: "logd სერვერი <logd@example.ge>", To: []string{c.to}}
		fmt.Sscan(port, &m.Port)
		if err := m.check(); err != nil {
			t.Fatal(c.name, err)
		}
		err := m.send(context.Background(), "[logd] გადახდა\r\nBcc: x@y", strings.Repeat("შეცდომა ბევრია.\n", 40)+".\nend", m.To)[c.to]
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if err != nil || len(srv.got) != 1 || srv.user != c.user || srv.safe != c.safe {
			t.Errorf("%s: %v, user %q, safe %v, %d messages", c.name, err, srv.user, srv.safe, len(srv.got))
			continue
		}
		subject, body, h := open(t, srv.got[0])
		if subject != "[logd] გადახდა  Bcc: x@y" || h.Get("Bcc") != "" || !strings.HasSuffix(body, "შეცდომა ბევრია.\n.\nend") || h.Get("To") != c.to || h.Get("Auto-Submitted") == "" {
			t.Errorf("%s: %q\n%v\n%s", c.name, subject, h, body)
		}
		if a, err := mail.ParseAddress(h.Get("From")); err != nil || a.Name != "logd სერვერი" {
			t.Error(a, err)
		}
		if _, err := h.Date(); err != nil {
			t.Error(err)
		}
	}
	m := Mail{On: true, Host: "127.0.0.1", Port: 1, Security: "none", From: "a@b.ge", To: []string{"a@b.ge"}}
	if err := m.send(context.Background(), "x", "y", m.To)["a@b.ge"]; err == nil || !strings.Contains(err.Error(), "refused") {
		t.Error(err)
	}
}

/* ---------- Telegram ---------- */

const bot = "123456789:AAEhBOweik6ad9rQXVEuVcPGOeTTVaVhWK8"

func telegram(t *testing.T, f func(method string, q map[string]any) string) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q map[string]any
		json.NewDecoder(r.Body).Decode(&q)
		p := strings.Split(r.URL.Path, "/")
		if p[1] != "bot"+bot {
			w.WriteHeader(401)
			io.WriteString(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
			return
		}
		io.WriteString(w, f(p[2], q))
	}))
	t.Cleanup(s.Close)
	old := telegramAPI
	telegramAPI = s.URL + "/bot"
	t.Cleanup(func() { telegramAPI = old })
}

func TestTelegram(t *testing.T) {
	var got []map[string]any
	telegram(t, func(method string, q map[string]any) string {
		if method == "getUpdates" {
			return `{"ok":true,"result":[{"message":{"chat":{"id":55,"first_name":"Nika","last_name":"G"}}},{"my_chat_member":{"chat":{"id":-1001234567890,"title":"NOC"}}},{"message":{"chat":{"id":-1001234567890,"title":"NOC"}}},{"poll":{}}]}`
		}
		if q["chat_id"] == "-5" {
			return `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-1005}}`
		}
		if q["chat_id"] == "-9" {
			return `{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked from the group chat"}`
		}
		if q["chat_id"] == "-7" {
			return `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 7","parameters":{"retry_after":7}}`
		}
		got = append(got, q)
		return `{"ok":true,"result":{}}`
	})
	tg := Telegram{On: true, Token: bot, Chats: []string{"55"}}
	l, err := tg.Find(context.Background())
	if err != nil || len(l) != 2 || l[0] != (Chat{"-1001234567890", "NOC"}) || l[1] != (Chat{"55", "Nika G"}) {
		t.Error(l, err)
	}
	if moved, err := tg.send(context.Background(), "55", "<b>x</b>"); err != nil || moved != "" || got[0]["text"] != "<b>x</b>" || got[0]["parse_mode"] != "HTML" {
		t.Error(moved, err, got)
	}
	if moved, err := tg.send(context.Background(), "-5", "x"); err != nil || moved != "-1005" || got[1]["chat_id"] != "-1005" {
		t.Error(moved, err, got)
	}
	_, err = tg.send(context.Background(), "-7", "x")
	if x, ok := err.(later); !ok || x.after != 7*time.Second {
		t.Error(err)
	}
	_, err = tg.send(context.Background(), "-9", "x")
	if _, ok := err.(final); !ok || !strings.Contains(err.Error(), "kicked") {
		t.Error(err)
	}
	tg.Token = "123456789:wrongwrongwrongwrongwrong"
	if _, err = tg.send(context.Background(), "55", "x"); err == nil || !strings.Contains(err.Error(), "Unauthorized") || strings.Contains(err.Error(), "wrong") {
		t.Error(err)
	}
	telegramAPI = "http://127.0.0.1:1/bot"
	if _, err = tg.send(context.Background(), "55", "x"); err == nil || strings.Contains(err.Error(), "wrong") {
		t.Error("the token is in the error:", err)
	}
}

/* ---------- Zabbix ---------- */

type zabbixServer struct {
	addr string
	mu   sync.Mutex
	got  []value
	bad  bool
	off  bool
}

func (z *zabbixServer) run(t *testing.T) *zabbixServer {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	z.addr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			head := make([]byte, 13)
			io.ReadFull(c, head)
			b := make([]byte, binary.LittleEndian.Uint32(head[5:]))
			io.ReadFull(c, b)
			var q struct {
				Request string
				Data    []value
			}
			err = json.Unmarshal(b, &q)
			z.mu.Lock()
			if z.off || err != nil || string(head[:5]) != "ZBXD\x01" || q.Request != "sender data" {
				c.Close()
				z.mu.Unlock()
				continue
			}
			failed := 0
			if z.bad {
				failed = len(q.Data)
			} else {
				z.got = append(z.got, q.Data...)
			}
			z.mu.Unlock()
			a := fmt.Sprintf(`{"response":"success","info":"processed: %d; failed: %d; total: %d; seconds spent: 0.000055"}`, len(q.Data)-failed, failed, len(q.Data))
			head = append([]byte("ZBXD\x01"), make([]byte, 8)...)
			binary.LittleEndian.PutUint32(head[5:], uint32(len(a)))
			c.Write(append(head, a...))
			c.Close()
		}
	}()
	return z
}

func (z *zabbixServer) events() (out []string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	for _, v := range z.got {
		if v.Key == "logd.event" {
			out = append(out, v.Value)
		}
	}
	return out
}

/* ---------- all together ---------- */

func alert(no int64, kind, host, app string, text say.Text) watch.Change {
	return watch.Change{Alert: watch.Alert{No: no, Kind: kind, Host: host, App: app, Start: 1798616220000, Text: text}}
}

func georgian(s string) string {
	if s == "Over: {0}" {
		return "დასრულდა: {0}"
	}
	return s
}

func TestSender(t *testing.T) {
	m, z := (&smtpServer{}).run(t), (&zabbixServer{}).run(t)
	var mu sync.Mutex
	var chats []string
	fail := true
	telegram(t, func(_ string, q map[string]any) string {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return `{"ok":false,"description":"Bad Gateway"}`
		}
		chats = append(chats, q["text"].(string))
		return `{"ok":true}`
	})
	host, port, _ := net.SplitHostPort(m.addr)
	set := Settings{Lang: "en", Base: "https://10.0.0.5:8443/", Mail: Mail{On: true, Host: host, Security: "none", From: "logd@example.ge", To: []string{"a@example.ge"}},
		Telegram: Telegram{On: true, Token: bot, Chats: []string{"55"}}, Zabbix: Zabbix{On: true, Server: z.addr, Host: "logd"}}
	fmt.Sscan(port, &set.Mail.Port)
	x := New()
	x.Settings = func() Settings { return set }
	x.Words = func(l string) say.Words {
		if l == "ka" {
			return georgian
		}
		return nil
	}
	x.Name, x.Loc = func(ip string) string { return map[string]string{"10.0.0.1": "app-1"}[ip] }, time.FixedZone("", 4*3600)
	x.Numbers = func() map[string]string { return map[string]string{"logd.alerts": "2"} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { x.Run(ctx); close(done) }()

	a := alert(1, watch.Errors, "10.0.0.1", "pay", say.T("{0} errors in 5 minutes, usually not more than {1}", 14200, 12))
	a.Alert.Title = "Payment … failed <b> & more"
	b := alert(2, watch.Silent, "10.0.0.1", "", say.T("No logs for {0} minutes", 17))
	x.Send([]watch.Change{a, b})
	quiet := a
	quiet.Over, quiet.Quiet, quiet.Alert.End = true, true, a.Alert.Start+60000
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	wait("no mail", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return len(m.got) == 1 })
	subject, body, _ := open(t, m.got[0])
	if subject != "[logd] 2 alerts: pay, app-1; app-1" || body != "pay, app-1\n14,200 errors in 5 minutes, usually not more than 12\nMost often: Payment … failed <b> & more\nSince 2026-12-30 11:37\nhttps://10.0.0.5:8443/#/alerts?no=1\n\n"+
		"app-1\nNo logs for 17 minutes\nSince 2026-12-30 11:37\nhttps://10.0.0.5:8443/#/alerts?no=2\n\n" {
		t.Errorf("%s\n%s", subject, body)
	}
	wait("nothing in Zabbix", func() bool { return len(z.events()) == 2 })
	if e := z.events(); e[0] != "PROBLEM|1|warning|pay, app-1: 14,200 errors in 5 minutes, usually not more than 12. Most often: Payment … failed <b> & more" || e[1] != "PROBLEM|2|high|app-1: No logs for 17 minutes" {
		t.Errorf("%q", e)
	}
	wait("no numbers", func() bool { z.mu.Lock(); defer z.mu.Unlock(); return len(z.got) >= 3 })
	wait("no error of Telegram", func() bool { return x.Status()[ByTelegram].Error != nil })
	if s := x.Status()[ByTelegram]; s.Waiting != 2 || s.Bad == 0 || !strings.Contains(s.Error.String(), "Bad Gateway") {
		t.Errorf("%+v", s)
	}

	// what waits is still there after a restart
	cancel()
	<-done
	x.Send([]watch.Change{quiet})
	dump, err := x.Dump()
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	set.Lang = "ka"
	y := New()
	y.Settings, y.Words, y.Name, y.Loc, y.Numbers = x.Settings, x.Words, x.Name, x.Loc, x.Numbers
	if err := y.Load(dump); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go y.Run(ctx)
	wait("no message in Telegram", func() bool { mu.Lock(); defer mu.Unlock(); return len(chats) == 1 })
	if s := chats[0]; s != "🟠 <b>pay, app-1</b>\n14\u00a0200 errors in 5 minutes, usually not more than 12\nMost often: Payment … failed &lt;b&gt; &amp; more\nSince 2026-12-30 11:37\n<a href=\"https://10.0.0.5:8443/#/alerts?no=1\">Open</a>\n\n"+
		"🔴 <b>app-1</b>\nNo logs for 17 minutes\nSince 2026-12-30 11:37\n<a href=\"https://10.0.0.5:8443/#/alerts?no=2\">Open</a>\n\n" {
		t.Error(s)
	}
	wait("the alert stays open in Zabbix", func() bool { return len(z.events()) == 3 })
	if e := z.events()[2]; e != "OK|1|warning|pay, app-1: It is closed after 1 min" {
		t.Error(e)
	}
	if n := len(m.got); n != 1 {
		t.Error("a mail about something that is no news", n)
	}
	z.mu.Lock()
	z.bad = true
	z.mu.Unlock()
	if _, err := y.Test(ctx, ByZabbix, set); err == nil || !strings.Contains(err.Error(), "does it have the template") {
		t.Error(err)
	}
}

// One wrong address must not keep the messages from the others, and nobody gets a message twice.
func TestRecipients(t *testing.T) {
	m := (&smtpServer{}).run(t)
	var mu sync.Mutex
	chats, broken := map[string][]string{}, true
	telegram(t, func(_ string, q map[string]any) string {
		mu.Lock()
		defer mu.Unlock()
		c := q["chat_id"].(string)
		switch {
		case c == "3" && broken:
			return `{"ok":false,"error_code":500,"description":"Internal Server Error"}`
		case c == "2":
			return `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`
		}
		chats[c] = append(chats[c], q["text"].(string))
		return `{"ok":true}`
	})
	host, port, _ := net.SplitHostPort(m.addr)
	set := Settings{Lang: "en", Mail: Mail{On: true, Host: host, Security: "none", From: "logd@example.ge", To: []string{"nobody@example.ge", "a@example.ge", "b@example.ge"}},
		Telegram: Telegram{On: true, Token: bot, Chats: []string{"1", "2", "3"}}}
	fmt.Sscan(port, &set.Mail.Port)
	x := New()
	x.Settings, x.Loc, x.Name = func() Settings { return set }, time.UTC, func(ip string) string { return ip }
	x.Words = func(string) say.Words { return nil }
	turn := func(name string) Status { // like Run, but without waiting
		x.mu.Lock()
		c := x.channels[name]
		c.next = time.Time{}
		x.mu.Unlock()
		x.work(context.Background(), name, c, set)
		return x.Status()[name]
	}
	x.Send([]watch.Change{alert(1, watch.Silent, "db-1", "", say.T("No logs for {0} minutes", 17))})
	if s := turn(ByMail); s.Waiting != 0 || !s.Some || s.OK == 0 || s.Bad == 0 || !strings.Contains(s.Error.String(), "nobody@example.ge: 550") {
		t.Errorf("%+v", s)
	}
	if len(m.got) != 1 || len(m.to) != 2 {
		t.Error(m.to, m.got)
	}
	if s := turn(ByTelegram); s.Waiting != 1 || !s.Some || !strings.Contains(s.Error.String(), "Chat 2: Telegram: Forbidden") || len(chats["1"]) != 1 {
		t.Errorf("%+v %v", s, chats)
	}

	// the third chat gets everything later, the first one only what is new
	x.Send([]watch.Change{alert(2, watch.Silent, "db-2", "", say.T("No logs for {0} minutes", 18))})
	if s := turn(ByTelegram); s.Waiting != 2 || len(chats["1"]) != 2 || strings.Contains(chats["1"][1], "db-1") {
		t.Errorf("%+v %v", s, chats)
	}
	b, err := x.Dump()
	if err != nil {
		t.Fatal(err)
	}
	if x.channels = New().channels; x.Load(b) != nil {
		t.Fatal(err)
	}
	mu.Lock()
	broken = false
	mu.Unlock()
	if s := turn(ByTelegram); s.Waiting != 0 || len(chats["1"]) != 2 || len(chats["3"]) != 1 || !strings.Contains(chats["3"][0], "db-1") || !strings.Contains(chats["3"][0], "db-2") {
		t.Errorf("%+v %v", s, chats)
	}

	// without a wrong address there is no error any more
	set.Mail.To, set.Telegram.Chats = set.Mail.To[1:], []string{"1", "3"}
	x.Again()
	if s := x.Status()[ByMail]; s.Error != nil || s.Bad != 0 || s.Some {
		t.Errorf("%+v", s)
	}
	over := alert(2, watch.Silent, "db-2", "", say.Text{})
	over.Over, over.Alert.End = true, over.Alert.Start+3600_000
	x.Send([]watch.Change{over})
	if s := turn(ByMail); s.Error != nil || len(m.got) != 2 {
		t.Errorf("%+v", s)
	}
	if s := turn(ByTelegram); s.Error != nil || len(chats["1"]) != 3 || len(chats["3"]) != 2 {
		t.Errorf("%+v %v", s, chats)
	}

	// if nobody gets it, it waits, because somebody may correct the address
	set.Mail.To = []string{"nobody@example.ge"}
	x.Send([]watch.Change{over, alert(3, watch.Silent, "db-3", "", say.T("No logs for {0} minutes", 18))})
	if s := turn(ByMail); s.Waiting != 2 || s.Some || s.Error == nil {
		t.Errorf("%+v", s)
	}
	set.Mail.To = []string{"a@example.ge"}
	if s := turn(ByMail); s.Waiting != 0 || s.Error != nil {
		t.Errorf("%+v", s)
	}
	if subject, _, _ := open(t, m.got[2]); subject != "[logd] New: 1, over: 1. db-3" {
		t.Error(subject)
	}

	// what is too old leaves the queue while one chat still waits for it
	broken = true
	set.Telegram.Chats = []string{"1", "3"}
	for i := range 3 {
		x.Send([]watch.Change{alert(int64(10+i), watch.Silent, fmt.Sprint("x-", i), "", say.T("No logs for {0} minutes", 18))})
		turn(ByTelegram)
	}
	x.mu.Lock()
	x.channels[ByTelegram].drop(4) // two are from before
	x.mu.Unlock()
	broken = false
	n := len(chats["1"])
	if s := turn(ByTelegram); s.Waiting != 0 || len(chats["1"]) != n || !strings.Contains(chats["3"][len(chats["3"])-1], "x-2") || strings.Contains(chats["3"][len(chats["3"])-1], "x-1") {
		t.Errorf("%+v %v", s, chats)
	}
	if w := (writer{name: x.Name, loc: time.UTC}); w.subject([]watch.Change{over, over, over, over}) != "[logd] 4 alerts are over: db-2; db-2; db-2" {
		t.Error(w.subject([]watch.Change{over, over, over, over}))
	}
}

func TestLongMessages(t *testing.T) {
	w := writer{name: func(s string) string { return s }, loc: time.UTC, base: "https://10.0.0.5:8443"}
	var l []watch.Change
	for i := range 80 {
		c := alert(int64(i), watch.Errors, "10.0.0.1", "app", say.T("{0} errors", i))
		c.Alert.Title = strings.Repeat("შეცდომა ", 200)
		l = append(l, c)
	}
	if s := w.html(l); len(s) > 4096 || !strings.Contains(s, " more") || strings.Count(s, "<b>") != strings.Count(s, "</b>") || strings.Count(s, "<a ") != strings.Count(s, "</a>") {
		t.Error(len(s), s[len(s)-300:])
	}
	if s := w.plain(l); !strings.HasSuffix(s, "30 more\n") {
		t.Error(s[len(s)-300:])
	}
	if s := w.subject(l); len(s) > 300 {
		t.Error(s)
	}
	if s := w.event(l[0]); strings.Contains(s, "\n") || len([]rune(s)) > 1600 {
		t.Error(s)
	}
}
