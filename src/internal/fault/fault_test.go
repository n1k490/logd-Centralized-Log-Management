package fault

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"logd/internal/event"
	"logd/internal/format"
)

// record reads a line as the receiver does.
func record(app, text string) *event.Event {
	first, _, _ := strings.Cut(text, "\n")
	l := format.Parse([]byte(first), time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC), time.UTC)
	e := &event.Event{App: app, Level: event.Error, Msg: text, Logger: string(l.Logger), Body: uint16(format.Units([]byte(first[:l.Body]))), TS: 1}
	if l.Kind == format.App {
		e.Head = uint16(l.Body)
	}
	return e
}

const java = "\n\tat java.base/java.net.SocketInputStream.socketRead0(Native Method)\n\tat deployment.pay.war//ge.bank.pay.Gateway.call(Gateway.java:%d)\n\tat org.springframework.web.X.y(X.java:9)\n\tat ge.bank.api.Rest.pay(Rest.java:12)"

// Every list is one error in different records.
var same = [][]string{
	{"2026-12-28 21:50:12,123 ERROR [ge.bank.pay.Gateway] (default task-12) Payment gateway did not answer in 30000 ms, requestId=8b9b1d64-6828-8d78-65d8-b1379ad6e8eb",
		"2026-12-29 01:05:02,001 ERROR [ge.bank.pay.Gateway] (default task-7) Payment gateway did not answer in 28111 ms, requestId=11111111-6828-8d78-65d8-b1379ad6e8eb"},
	{"2026-12-28 21:50:12,123 ERROR [ge.bank.pay.Refund] (default task-12) Payment gateway did not answer in 30000 ms, requestId=8b9b1d64-6828-8d78-65d8-b1379ad6e8eb"}, // another class
	{"2026-12-28 21:50:12,123 ERROR [ge.bank.pay.Service] (default task-12) Payment 991827 failed" + fmt.Sprintf("\njava.lang.RuntimeException: wrapped"+java+"\nCaused by: java.net.SocketTimeoutException: Read timed out"+java, 55, 55),
		"2026-12-28 21:50:13,123 ERROR [ge.bank.pay.Service] (default task-12) Payment 991828 failed" + fmt.Sprintf("\njava.lang.RuntimeException: wrapped"+java+"\nCaused by: java.net.SocketTimeoutException: Read timed out"+java, 58, 58)},
	{"2026-12-28 21:50:12,123 ERROR [ge.bank.pay.Service] (default task-12) Payment 991827 failed" + fmt.Sprintf("\njava.lang.RuntimeException: wrapped"+java+"\nCaused by: java.net.ConnectException: Connection refused"+java, 55, 55)},
	{"2026-12-28 21:50:12,123 ERROR [org.hibernate.SqlHelper] (default task-1) ERROR: relation \"users\" does not exist\n  Position: 15"},
	{"2026-12-28 21:50:12,123 ERROR [org.hibernate.SqlHelper] (default task-1) ERROR: relation \"orders\" does not exist\n  Position: 7"}, // only two tables, so both are interesting
	{"2026/12/28 21:50:12 [error] 77#0: *5 connect() failed (111: Connection refused) while connecting to upstream, client: 10.1.2.3, server: api.example.ge, request: \"GET /a/b?x=1 HTTP/1.1\", upstream: \"http://10.0.0.5:8080/a/b?x=1\", host: \"api.example.ge\"",
		"2026/12/28 21:50:19 [error] 77#0: *9 connect() failed (111: Connection refused) while connecting to upstream, client: 10.1.7.3, server: api.example.ge, request: \"POST /pay HTTP/1.1\", upstream: \"http://10.0.0.6:8080/pay\", host: \"api.example.ge\", referrer: \"https://x/\""},
	{"2026/12/28 21:50:12 [error] 77#0: *5 connect() failed (111: Connection refused) while connecting to upstream, client: 10.1.2.3, server: moodle.example.ge, request: \"GET /a/b?x=1 HTTP/1.1\", upstream: \"http://10.0.0.5:8080/a/b?x=1\", host: \"moodle.example.ge\""},
	{"2026/12/28 21:50:12 [error] 77#0: *5 upstream timed out (110: Connection timed out) while reading response header from upstream, client: 10.1.2.3, server: api.example.ge, request: \"GET /a HTTP/1.1\""},
	{`10.1.2.3 - - [28/Dec/2026:21:50:12 +0400] "GET /api/orders/15/items?page=2 HTTP/1.1" 502 5 "-" "curl"`, `10.1.2.9 - nika [28/Dec/2026:21:50:19 +0400] "GET /api/orders/9917/items HTTP/2.0" 502 157 "https://x" "Mozilla/5.0"`},
	{`10.1.2.3 - - [28/Dec/2026:21:50:12 +0400] "GET /api/orders/15/items?page=2 HTTP/1.1" 504 5 "-" "curl"`},
	{"2026-12-28 21:50:12.123 +04 [1234] ERROR:  duplicate key value violates unique constraint \"orders_pkey\"", "2026-12-28 21:50:19.123 +04 [99] ERROR:  duplicate key value violates unique constraint \"orders_pkey\""},
	{"2026-12-28 21:50:12.123 +04 [1234] ERROR:  deadlock detected"},
	{"%LINEPROTO-3-UPDOWN: Line protocol on Interface GigabitEthernet0/1, changed state to down", "%LINEPROTO-3-UPDOWN: Line protocol on Interface GigabitEthernet0/22, changed state to down"},
	{"%ASA-3-713194: Group = vpn1, IP = 10.9.1.5, Sending IKE Delete With Reason message: Session timeout", "%ASA-3-713194: Group = vpn2, IP = 10.9.1.9, Sending IKE Delete With Reason message: Session timeout"},
	{"%ASA-3-713902: Group = vpn1, IP = 10.9.1.5, Sending IKE Delete With Reason message: Session timeout"},
	{`{"time":"2026-12-28T21:50:12Z","level":"error","msg":"cannot send mail","err":"dial tcp 10.0.0.5:25: i/o timeout","id":15}`, `{"level":"error","time":"2026-12-29T00:00:01Z","id":77,"err":"dial tcp 10.0.0.7:25: i/o timeout","msg":"cannot send mail"}`},
	{`time="2026-12-28T21:50:12Z" level=error msg="cannot pull image" error="unauthorized" image="x/y:15" pod=a-77`, `time="2026-12-28T21:51:12Z" level=error msg="cannot pull image" error="unauthorized" image="x/z:1" pod=b-1`},
	{`date=2026-12-28 time=21:50:12 devname="FG" devid="F1" logid="0419016384" type="utm" subtype="ips" level="error" srcip=1.2.3.4 action="dropped" msg="tcp_port: Scan"`, `date=2026-12-29 time=11:50:12 devname="FG" devid="F1" logid="0419016384" type="utm" subtype="ips" level="error" srcip=9.9.9.9 action="dropped" msg="tcp_port: Scan"`},
	{`RT_SCREEN_TCP [junos@2636.1.1.1.2.39 attack-name="SYN flood!" source-address="1.2.3.4" source-port="4444" destination-address="10.1.1.1" source-zone-name="untrust" action="drop"]`, `RT_SCREEN_TCP [junos@2636.1.1.1.2.39 attack-name="SYN flood!" source-address="77.2.3.9" source-port="51" destination-address="10.1.1.7" source-zone-name="dmz" action="drop"]`},
	{`RT_SCREEN_TCP [junos@2636.1.1.1.2.39 attack-name="TCP port scan!" source-address="1.2.3.4" source-port="4444" destination-address="10.1.1.1" source-zone-name="untrust" action="drop"]`},
	{`[action:"Drop"; ifdir:"inbound"; loguid:"{0x5ab27965,0x0,0x5b20a8c0,0x7d5707b6}"; attack:"Address spoofing"; src:"10.0.0.1"; dst:"8.8.8.8"]`, `[action:"Drop"; ifdir:"outbound"; loguid:"{0x77777777,0x1,0x5b20a8c0,0x7d5707b7}"; attack:"Address spoofing"; src:"10.0.9.1"; dst:"8.8.4.4"]`},
	{`[action:"Drop"; ifdir:"inbound"; loguid:"{0x5ab27965,0x0,0x5b20a8c0,0x7d5707b6}"; attack:"Port scan"; src:"10.0.0.1"; dst:"8.8.8.8"]`},
	{"An account failed to log on.\r\n\r\nSubject:\r\n\tSecurity ID:\t\tS-1-0-0\r\n\tAccount Name:\t\t-\r\n\tLogon ID:\t\t0x0\r\n\r\nLogon Type:\t\t\t3\r\n\r\nAccount For Which Logon Failed:\r\n\tAccount Name:\t\tnika\r\n\r\nProcess Information:\r\n\tCaller Process Name:\tC:\\Windows\\System32\\lsass.exe", "An account failed to log on.\r\n\r\nSubject:\r\n\tSecurity ID:\t\tS-1-5-18\r\n\tAccount Name:\t\tDC1$\r\n\tLogon ID:\t\t0x3E7\r\n\r\nLogon Type:\t\t\t10\r\n\r\nAccount For Which Logon Failed:\r\n\tAccount Name:\t\tadmin\r\n\r\nProcess Information:\r\n\tCaller Process Name:\tC:\\Windows\\System32\\winlogon.exe"},
	{"The DNS Server service terminated unexpectedly.  It has done this 1 time(s).", "The DNS Server service terminated unexpectedly.  It has done this 7 time(s)."},
	{"2026-12-28 21:50:12,123 ERROR app.views Internal Server Error: /pay/15\nTraceback (most recent call last):\n  File \"/usr/lib/python3.9/site-packages/django/core/x.py\", line 47, in inner\n    r = get(request)\n  File \"/srv/app/pay.py\", line 88, in charge\n    raise ValueError(x)\nValueError: invalid amount 15",
		"2026-12-28 21:50:15,123 ERROR app.views Internal Server Error: /pay/99\nTraceback (most recent call last):\n  File \"/usr/lib/python3.9/site-packages/django/core/x.py\", line 47, in inner\n    r = get(request)\n  File \"/srv/app/pay.py\", line 91, in charge\n    raise ValueError(x)\nValueError: invalid amount 7"},
	{"error: PAM: Authentication failure for root from 10.1.1.1", "error: PAM: Authentication failure for root from 10.1.1.77"},
	{"PHP Fatal error:  Uncaught Error: Call to undefined function foo() in /var/www/html/a.php:12\nStack trace:\n#0 {main}\n  thrown in /var/www/html/a.php on line 12"},
	{"[4242.123456] Out of memory: Killed process 991 (java) total-vm:8123456kB, anon-rss:4123456kB, file-rss:0kB, UID:1001", "[9942.123456] Out of memory: Killed process 15 (java) total-vm:8123123kB, anon-rss:4123123kB, file-rss:4kB, UID:1001"},
	{"2026-12-28 21:50:12,123 ERROR [ge.app.Sms] (t-1) გაგზავნა ვერ მოხერხდა: ნომერი 599123456", "2026-12-28 21:50:12,123 ERROR [ge.app.Sms] (t-2) გაგზავნა ვერ მოხერხდა: ნომერი 577000000"},
	{"2026-12-28 21:50:12,123 ERROR [ge.app.Sms] (t-1) გაგზავნა ვერ მოხერხდა: ლიმიტი ამოიწურა"},
	{"ORA-00942: table or view does not exist", "ORA-00942: table or view does not exist"},
	{"ORA-01017: invalid username/password; logon denied"},
	{"2026-12-28 21:50:12,123 ERROR [ge.app.Http] (t-1) Remote service returned status 503 after 120 ms", "2026-12-28 21:50:12,123 ERROR [ge.app.Http] (t-1) Remote service returned status 503 after 99 ms"},
	{"2026-12-28 21:50:12,123 ERROR [ge.app.Http] (t-1) Remote service returned status 404 after 120 ms"},
	{"2026-12-28 21:50:12,123 ERROR [ge.app.Dates] (t-1) Cannot parse 'Mon Dec 28 10:11:12 GET 2026'", "2026-12-28 21:50:12,123 ERROR [ge.app.Dates] (t-1) Cannot parse 'Fri Jan 2 08:00:00 GET 2027'"},
	{"2026-12-28 21:50:12,123 ERROR [ge.app.Ids] (t-1) not found: [1, 2, 3]", "2026-12-28 21:50:12,123 ERROR [ge.app.Ids] (t-1) not found: [44]"},
	{"2026-12-28 21:50:12,123 ERROR [stderr] (default task-1) java.lang.NullPointerException"},
	{"2026-12-28 21:50:12,123 ERROR [org.jboss.as.ejb3.invocation] (default task-9) WFLYEJB0034: Jakarta Enterprise Beans Invocation failed on component PaymentBean for method public abstract java.util.List ge.bank.PaymentLocal.find(java.lang.String,int): jakarta.ejb.EJBTransactionRolledbackException: Transaction rolled back" + fmt.Sprintf(java+"\nCaused by: jakarta.persistence.PersistenceException: Converting 15"+java, 5, 5),
		"2026-12-28 21:50:12,123 ERROR [org.jboss.as.ejb3.invocation] (default task-3) WFLYEJB0034: Jakarta Enterprise Beans Invocation failed on component PaymentBean for method public abstract java.util.List ge.bank.PaymentLocal.find(java.lang.String,int): jakarta.ejb.EJBTransactionRolledbackException: Transaction rolled back" + fmt.Sprintf(java+"\nCaused by: jakarta.persistence.PersistenceException: Converting 16"+java, 5, 5)},
	{"2026-12-28T21:50:12.123+04:00 ERROR 4242 --- [billing] [nio-8080-exec-3] o.a.c.c.C.[.[.[/].[dispatcherServlet]    : Servlet.service() for servlet [dispatcherServlet] in context with path [] threw exception [Request processing failed: java.lang.IllegalStateException: Order 15 is locked] with root cause\n\njava.lang.IllegalStateException: Order 15 is locked" + fmt.Sprintf(java, 15),
		"2026-12-28T21:51:12.123+04:00 ERROR 4242 --- [billing] [nio-8080-exec-13] o.a.c.c.C.[.[.[/].[dispatcherServlet]    : Servlet.service() for servlet [dispatcherServlet] in context with path [] threw exception [Request processing failed: java.lang.IllegalStateException: Order 99 is locked] with root cause\n\njava.lang.IllegalStateException: Order 99 is locked" + fmt.Sprintf(java, 15)},
	{"2026-12-28 21:50:12.123 ERROR 77 --- [           main] o.s.b.d.LoggingFailureAnalysisReporter   : \n\n***************************\nAPPLICATION FAILED TO START\n***************************\n\nDescription:\n\nWeb server failed to start. Port 8080 was already in use.\n"},
	{"Exception in thread \"worker-12\" java.lang.OutOfMemoryError: Java heap space" + fmt.Sprintf(java, 7), "Exception in thread \"worker-3\" java.lang.OutOfMemoryError: Java heap space" + fmt.Sprintf(java, 7)},
	{"TypeError: Cannot read properties of undefined (reading 'id')\n    at Pay.charge (/app/src/pay.js:10:15)\n    at process.processTicksAndRejections (node:internal/process/task_queues:95:5)", "TypeError: Cannot read properties of undefined (reading 'id')\n    at Pay.charge (/app/src/pay.js:12:15)\n    at Next.x (/app/src/x.js:1:2)"},
	{"TypeError: Cannot read properties of undefined (reading 'id')\n    at Refund.charge (/app/src/refund.js:10:15)"},
	{"E1230 10:11:12.123456   12345 reflector.go:138] pkg/client.go:167: Failed to watch *v1.Pod: failed to list *v1.Pod: Unauthorized", "E1231 01:11:12.123456   345 reflector.go:138] pkg/client.go:167: Failed to watch *v1.Pod: failed to list *v1.Pod: Unauthorized"},
	{"Server be_api/web-1 is DOWN, reason: Layer4 connection problem, info: \"Connection refused\", check duration: 0ms. 1 active and 0 backup servers left.", "Server be_api/web-2 is DOWN, reason: Layer4 connection problem, info: \"Connection refused\", check duration: 12ms. 0 active and 0 backup servers left."},
	{"System.InvalidOperationException: Sequence contains no elements\r\n   at System.Linq.ThrowHelper.ThrowNoElementsException()\r\n   at Bank.Pay.Find(Int32 id) in C:\\src\\Pay.cs:line 12", "System.InvalidOperationException: Sequence contains no elements\r\n   at System.Linq.ThrowHelper.ThrowNoElementsException()\r\n   at Bank.Pay.Find(Int32 id) in C:\\src\\Pay.cs:line 14"},
	{"2026-12-28 21:50:12,123 ERROR [ge.app.Mail] (t-1) cannot send to nika.g@example.ge: mailbox full", "2026-12-28 21:50:12,123 ERROR [ge.app.Mail] (t-1) cannot send to giorgi@example.com: mailbox full"},
	{"2026-12-28 21:50:12,123 ERROR [ge.app.Mdl] (t-1) cannot open https://moodle.example.ge/course/view.php?id=15&x=[1]: timeout", "2026-12-28 21:50:12,123 ERROR [ge.app.Mdl] (t-1) cannot open https://moodle.example.ge/course/view.php?id=3: timeout"},
}

// Names and other words that change are learned from the records themselves.
func TestLearn(t *testing.T) {
	g := New()
	say := func(f string, a ...any) ID { return g.Of(record("app", fmt.Sprintf(f, a...))) }
	names := strings.Fields("nika giorgi ana luka mariam dato elene saba tamar levan")
	first := say("user nika not found")
	for _, n := range names {
		say("user %s not found", n)
		say("payment %s", n)        // too short to say anything
		say("%s service failed", n) // two words: 20 different ones are needed
	}
	if f := g.Get(first); f.Title() != "user … not found" || f.n.Load() != int64(len(names)+1) {
		t.Errorf("not learned: %q, %d records", f.Title(), f.n.Load())
	}
	if say("user zaza not found") != g.Get(first).ID || len(g.Family(first)) != 7 {
		t.Error("a new name does not belong to it:", g.Family(first))
	}
	if say("user zaza not allowed") == g.Get(first).ID {
		t.Error("another error was taken for the same")
	}
	if a, b := say("payment nika"), say("payment ana"); a == b {
		t.Error("two words were enough")
	}
	if a, b := say("nika service failed"), say("ana service failed"); a == b {
		t.Error("ten different ones were enough for two words")
	}
	for i := range 20 {
		say("%c%cx service failed", 'a'+i, 'b'+i)
	}
	if a, b := g.Get(say("nika service failed")), g.Get(say("new service failed")); a != b {
		t.Errorf("%q and %q", a.Title(), b.Title())
	}
	// two names in one line
	for i, n := range names {
		say("cannot copy %s to %s now", n, names[(i*3+1)%len(names)])
	}
	if a, b := g.Get(say("cannot copy x to y now")), g.Get(say("cannot copy nika to giorgi now")); a != b || a.Title() != "cannot copy … to … now" {
		t.Errorf("%q and %q", a.Title(), b.Title())
	}
	// numbers show it at once
	a, b := say("disk sda is broken"), say("disk 15 is broken")
	if g.Get(a) != g.Get(b) {
		t.Error("a number and a name in the same place")
	}
	// an exception for one of them keeps it apart
	kept := say("host alpha is gone away")
	g.Keep = func(id ID) bool { return id == kept }
	for _, n := range names {
		say("host %s is gone away", n)
	}
	if say("host alpha is gone away") != kept || g.Get(say("host zeta is gone away")).Title() != "host … is gone away" {
		t.Error("the exception was lost")
	}

	// everything is still known after a restart
	dump, changed := g.Dump()
	if !changed || g.Changed() {
		t.Error("changed")
	}
	h := New()
	if err := h.load(dump); err != nil {
		t.Fatal(err)
	}
	h.Keep = g.Keep
	for _, s := range []string{"user zaza not found", "user nika not found", "host alpha is gone away", "nika service failed", "disk sda is broken", "disk 99 is broken", "payment ana"} {
		if a, b := g.Get(g.Of(record("app", s))), h.Get(h.Of(record("app", s))); a.ID != b.ID || a.Title() != b.Title() || a.First != b.First {
			t.Errorf("%s: %q and after the restart %q", s, a.Title(), b.Title())
		}
	}
	if l := h.Fresh(); len(l) != 0 {
		t.Errorf("%d new ones after the restart, the first is %q", len(l), l[0].Title())
	}
}

// A program that writes nonsense must not fill the memory.
func TestNonsense(t *testing.T) {
	g := New()
	x := uint64(1)
	word := func() string {
		x = x*6364136223846793005 + 1442695040888963407
		b := make([]byte, 3+(x>>60))
		for i := range b {
			b[i] = 'a' + byte(x>>(8+4*i)%26)
		}
		return string(b)
	}
	start := time.Now()
	const n = 50000
	for i := range n {
		var l []string
		for range 2 + i%9 {
			l = append(l, word())
		}
		g.Of(record("app", strings.Join(l, " ")))
		g.Of(record("app", "only "+word()))
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Error("too slow:", d)
	} else {
		t.Logf("%v for each", d/n/2)
	}
	for _, l := range g.alike {
		if len(l) > maxAlike+1 {
			t.Errorf("%d groups are alike", len(l))
		}
	}
	for i := range maxGroups + 100 {
		e := record("app"+fmt.Sprint(i), "text")
		e.TS = int64(i)
		g.Of(e)
	}
	if len(g.all) > maxGroups {
		t.Errorf("%d groups", len(g.all))
	}
}

func TestStructured(t *testing.T) {
	for in, want := range map[string]string{
		`RT_X [a@1 action="drop" src="1" reason="b \" c"]`: `RT_X, drop, b \" c`, `[action:"Drop"; x:"1"]`: "Drop", `RT_X [a@1 x="1"]`: "RT_X", `[a@1 x="1"]`: "",
		`[pool-1] message="boom"`: "", `[error] x`: "", `RT_X [a`: "", `two words [a@1 action="drop"]`: "", `[`: "", ``: "", `[a="`: "", `[action="`: "", `[action="\`: `\`,
	} {
		if got := structured(in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func FuzzRead(f *testing.F) {
	for _, l := range same {
		f.Add(l[0])
	}
	f.Add("0.\n at 0")
	f.Add(`A [b@1 action="x" reason="\`)
	g := New()
	f.Fuzz(func(t *testing.T, s string) {
		e := record("app", s)
		id := g.Of(e)
		if id == 0 {
			return
		}
		x := g.Get(id)
		if again := g.Get(g.Of(e)); again != x {
			t.Fatalf("%q is in %q and then in %q", s, x.Title(), again.Title())
		}
		if len(x.words) != (len(x.Text)-boolInt(len(x.Text) > 0)+len(x.Cause)-boolInt(len(x.Cause) > 0))/2 {
			t.Fatalf("%q: %d words, %q, %q", s, len(x.words), x.Text, x.Cause)
		}
	})
}

func BenchmarkLine(b *testing.B) {
	e := record("app", same[0][0])
	g := New()
	for b.Loop() {
		g.Of(e)
	}
}

func BenchmarkTrace(b *testing.B) {
	e := record("app", same[2][0]+strings.Repeat("\n\tat org.springframework.web.servlet.FrameworkServlet.service(FrameworkServlet.java:885)", 80))
	g := New()
	for b.Loop() {
		g.Of(e)
	}
}

func TestTracker(t *testing.T) {
	x := NewTracker()
	now := time.UnixMilli(1798000000000)
	send := func(host, app, text string, late bool) *event.Event {
		e := record(app, text)
		e.Host, e.Recv, e.TS, e.Late = host, now.UnixMilli(), now.UnixMilli(), late
		x.Take([]*event.Event{e})
		return e
	}
	recent := func() (n int) {
		for _, b := range x.Recent(now) {
			n += b.N
		}
		return n
	}
	a := send("h1", "pay", "ERROR: gateway did not answer in 15 ms", false)
	send("h2", "pay", "ERROR: gateway did not answer in 16 ms", false)
	send("h2", "pay", "ERROR: gateway did not answer in 17 ms", true)
	if recent() != 2 || a.Fault == 0 {
		t.Fatal(recent(), a.Fault)
	}
	list := []Exception{{No: 1, Kind: ID(a.Fault), Host: "h1"}, {No: 2, Text: "client 10.1.1.5", App: "pay"}, {No: 3, App: "test"}, {No: 4, Text: "disk .* full", Regex: true, Until: now.Add(time.Hour).UnixMilli()}}
	for _, e := range list {
		if err := e.Check(); err != nil {
			t.Error(err)
		}
	}
	x.SetExceptions(list)
	for _, c := range []struct {
		host, app, text  string
		counts, numbered bool
	}{
		{"h1", "pay", "ERROR: gateway did not answer in 99 ms", false, true},
		{"h2", "pay", "ERROR: gateway did not answer in 99 ms", true, true},
		{"h1", "pay", "ERROR: refused, client 10.1.1.5", false, false},
		{"h1", "pay", "ERROR: refused, client 10.1.1.6", true, true},
		{"h1", "web", "ERROR: refused, client 10.1.1.5", true, true},
		{"h7", "test", "ERROR: anything", false, true},
		{"h7", "x", "ERROR: disk sda is full", false, false},
	} {
		before := recent()
		e := send(c.host, c.app, c.text, false)
		if recent()-before != boolInt(c.counts) || (e.Fault != 0) != c.numbered {
			t.Errorf("%+v: counted %d, number %x", c, recent()-before, e.Fault)
		}
	}
	if h := x.Hits(); h[1].N != 1 || h[2].N != 1 || h[3].N != 1 || h[4].N != 1 || h[4].Last != now.UnixMilli() {
		t.Error(h)
	}
	b, err := x.Dump()
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(t.TempDir()+"/x", b, 0o600)
	now = now.Add(time.Hour)
	if e := send("h7", "x", "ERROR: disk sda is full", false); e.Fault == 0 || recent() != 1 {
		t.Error("an exception does not end", recent())
	}
	now = now.Add(4 * time.Minute)
	if recent() != 1 {
		t.Error(recent())
	}
	now = now.Add(time.Minute)
	if recent() != 0 {
		t.Error(recent())
	}
	dir := t.TempDir()
	if b, err = x.Dump(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(dir+"/x", b, 0o600)
	y := NewTracker()
	if err := y.Load(dir + "/x"); err != nil || y.Load(dir+"/no") != nil {
		t.Fatal(err)
	}
	y.SetExceptions(list[:2])
	if h := y.Hits(); len(h) != 2 || h[1].N != 1 || y.Since.UnixMilli() != x.Since.UnixMilli() || y.Get(ID(a.Fault)).Title() != "gateway did not answer in … ms" {
		t.Error(h, y.Since, y.Get(ID(a.Fault)))
	}
	for _, e := range []Exception{{}, {Text: " "}, {Text: "a(", Regex: true}, {Kind: 5, Text: "x"}, {Text: strings.Repeat("x", 3000)}, {App: "a\nb"}} {
		if e.Check() == nil {
			t.Errorf("no error for %+v", e)
		}
	}
}

func BenchmarkTake(b *testing.B) {
	x := NewTracker()
	e := record("app", same[0][0])
	e.Recv = 1798000000000
	l := []*event.Event{e}
	for b.Loop() {
		x.Take(l)
	}
}

func TestSame(t *testing.T) {
	g := New()
	seen := map[ID]string{}
	for _, l := range same {
		id := g.Of(record("app", l[0]))
		if old, twice := seen[id]; twice {
			t.Errorf("two errors look the same:\n%s\n%s", old, l[0])
		}
		seen[id] = l[0]
		for _, s := range l[1:] {
			if x := g.Of(record("app", s)); x != id {
				t.Errorf("one error looks like two:\n%s\n%s\n%s\n%s", l[0], g.Get(id).Title(), s, g.Get(x).Title())
			}
		}
		if f := g.Get(id); os.Getenv("SHOW") != "" {
			fmt.Printf("%s | %s | %s: %s | %s\n", f.Logger, f.Title(), f.Class, f.CauseText(), f.Place)
		}
	}
	for _, s := range []string{"2026-12-28 21:50:12,123 ERROR [stderr] (default task-1) \tat ge.bank.X.y(X.java:5)", "2026-12-28 21:50:12,123 ERROR [stderr] (default task-1) \t... 31 more", "2026-12-28 21:50:12,123 ERROR [stderr] (default task-1) Caused by: java.lang.X: y"} {
		if id := g.Of(record("app", s)); id != 0 {
			t.Errorf("a part of a stack trace became an error: %s", s)
		}
	}
}
