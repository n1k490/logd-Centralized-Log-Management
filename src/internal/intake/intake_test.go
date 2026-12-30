package intake

import (
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"logd/internal/event"
)

type sink struct {
	mu   sync.Mutex
	evs  []*event.Event
	gate chan struct{} // closed: open
}

func (k *sink) take(evs []*event.Event, wait bool) bool {
	if k.gate != nil {
		if !wait {
			return false
		}
		<-k.gate
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.evs = append(k.evs, evs...)
	return true
}

func (k *sink) wait(t *testing.T, n int) []*event.Event {
	t.Helper()
	for range 200 {
		k.mu.Lock()
		if len(k.evs) >= n {
			break
		}
		k.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	k.mu.TryLock()
	defer k.mu.Unlock()
	if len(k.evs) != n {
		for _, e := range k.evs {
			t.Logf("%s %s %q", e.App, e.Level, e.Msg)
		}
		t.Fatalf("got %d events, want %d", len(k.evs), n)
	}
	out := slices.Clone(k.evs)
	k.evs = nil
	return out
}

func start(t *testing.T, k *sink) *Server {
	s := &Server{Loc: time.FixedZone("", 4*3600), MaxEvent: 8 << 10, Mask: true, Sink: k.take, AppOf: func(h string) string { return "switch" }}
	if err := s.Start("127.0.0.1:0", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s
}

func dial(t *testing.T, s *Server) net.Conn {
	c, err := net.Dial("tcp", s.tcp.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func line(app, text string) string {
	return "<134>1 " + time.Now().Format(time.RFC3339Nano) + " web1 " + app + " - - - " + text + "\n"
}

func jboss(level, text string) string {
	return time.Now().In(time.FixedZone("", 4*3600)).Format("2006-01-02 15:04:05,000") + " " + level + " [ge.app.Pay] (default task-1) " + text
}

// Lines of a stack trace belong to their event, also when other applications write between them.
func TestTrace(t *testing.T) {
	k := &sink{}
	s := start(t, k)
	c := dial(t, s)
	fmt.Fprint(c, line("jboss", jboss("ERROR", "payment failed")),
		line("nginx", "nothing special"),
		line("jboss", "java.lang.IllegalStateException: no money"),
		line("worker", "\tat other.App.run(App.java:1)"),
		line("jboss", "\tat ge.app.Pay.run(Pay.java:10)"),
		line("nginx", "one more"),
		line("jboss", "Caused by: java.io.IOException"),
		line("jboss", jboss("INFO", "next")))
	evs := k.wait(t, 5)
	by := map[string][]string{}
	for _, e := range evs {
		by[e.App] = append(by[e.App], e.Level.String()+" "+e.Msg)
	}
	j := by["jboss"]
	if len(j) != 2 || strings.Count(j[0], "\n") != 3 || !strings.HasPrefix(j[0], "ERROR") || !strings.Contains(j[0], "no money") || !strings.Contains(j[0], "Pay.java:10") || !strings.HasSuffix(j[0], "Caused by: java.io.IOException") || !strings.HasPrefix(j[1], "INFO") {
		t.Fatalf("jboss: %q", j)
	}
	if len(by["nginx"]) != 2 || len(by["worker"]) != 1 || !strings.HasPrefix(by["worker"][0], "ERROR") {
		t.Fatalf("others: %q", by)
	}
	if e := evs[0]; e.Host != "127.0.0.1" || e.Hostname != "web1" || e.Facility != 16 {
		t.Fatalf("%+v", e)
	}
	if s.Lines.Load() != 8 {
		t.Fatalf("%d lines", s.Lines.Load())
	}
}

func TestLongTraceAndMask(t *testing.T) {
	k := &sink{}
	c := dial(t, start(t, k))
	fmt.Fprint(c, line("jboss", jboss("ERROR", "login password=Hunter2! failed")))
	for range 400 { // 400 lines of 40 bytes do not fit into 8 KB, the rest becomes a second event of the same level
		fmt.Fprint(c, line("jboss", "\tat ge.app.Pay.deep.call.run(Pay.java:10)"))
	}
	evs := k.wait(t, 3)
	for _, e := range evs {
		if e.Level != event.Error || e.Logger != "ge.app.Pay" || len(e.Msg) > 8<<10 || strings.Contains(e.Msg, "Hunter2") {
			t.Fatalf("%s %s %d %.80q", e.Level, e.Logger, len(e.Msg), e.Msg)
		}
	}
	if !strings.Contains(evs[0].Msg, "password=***") {
		t.Fatalf("%.100q", evs[0].Msg)
	}
}

// Both ways of framing, and a message that has its lines inside.
func TestFraming(t *testing.T) {
	k := &sink{}
	c := dial(t, start(t, k))
	m := strings.TrimSuffix(line("app", jboss("ERROR", "x")+"\njava.lang.X\n\tat a.b(C.java:1)"), "\n")
	fmt.Fprintf(c, "%d %s%d %s", len(m), m, len(m), m)
	for _, e := range k.wait(t, 2) {
		if strings.Count(e.Msg, "\n") != 2 || e.Level != event.Error {
			t.Fatalf("%q", e.Msg)
		}
	}
	fmt.Fprint(c, line("app", "last line without an end")[:60]) // a cut line at the end of the connection still counts
	c.Close()
	k.wait(t, 1)
}

func TestTimes(t *testing.T) {
	k := &sink{}
	c := dial(t, start(t, k))
	for _, y := range []string{"2001-01-01T00:00:00Z", "2099-01-01T00:00:00Z", "-"} { // a broken clock must not decide about the place in the list
		fmt.Fprintf(c, "<13>1 %s h app - - - hello\n", y)
	}
	fmt.Fprintf(c, "<13>1 %s h app - - - hello\n", time.Now().Add(-3*time.Hour).Format(time.RFC3339))
	for i, e := range k.wait(t, 4) {
		d := (e.Recv - e.TS) / 1000
		if i < 3 && d != 0 || i == 3 && (d < 3*3600-2 || d > 3*3600+2) {
			t.Fatalf("%d: %d seconds", i, d)
		}
	}
}

func TestUDP(t *testing.T) {
	k := &sink{}
	s := start(t, k)
	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", s.udpPort))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "<189>something without a name")
	fmt.Fprint(c, "<189>: 000123: *Mar  1 18:46:11: %SYS-5-CONFIG_I: Configured from console by vty2\n")
	evs := k.wait(t, 2)
	for _, e := range evs {
		if e.App != "switch" || e.Facility != 23 {
			t.Fatalf("%+v", e)
		}
	}
}

// When the database and the disk queue are full, TCP senders wait and nothing is lost. UDP cannot wait and is counted.
func TestFullQueue(t *testing.T) {
	k := &sink{gate: make(chan struct{})}
	s := start(t, k)
	c := dial(t, s)
	const n = 100000
	go func() {
		for i := range n {
			if _, err := fmt.Fprintf(c, "<13>1 - h app - - - line %d with some more text so that the buffers of the kernel are too small for everything\n", i); err != nil {
				return
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)
	if got := s.Lines.Load(); got > n/2 {
		t.Fatalf("did not wait: %d", got)
	}
	u, _ := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", s.udpPort))
	defer u.Close()
	fmt.Fprint(u, "<13>lost")
	for range 100 {
		if s.Dropped.Load() == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s.Dropped.Load() != 1 {
		t.Fatal("the lost packet was not counted")
	}
	close(k.gate)
	for range 500 {
		k.mu.Lock()
		got := len(k.evs)
		k.mu.Unlock()
		if got == n {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for i, e := range k.wait(t, n) {
		if !strings.HasPrefix(e.Msg, fmt.Sprintf("line %d ", i)) {
			t.Fatalf("%d: %q", i, e.Msg)
		}
	}
}

// Everything that has arrived before the stop is taken in, and an open event is completed.
func TestStop(t *testing.T) {
	k := &sink{}
	s := start(t, k)
	c := dial(t, s)
	for i := range 20000 {
		fmt.Fprintf(c, "<13>1 - h app - - - %d\n", i)
	}
	fmt.Fprint(c, line("jboss", jboss("ERROR", "open")), line("jboss", "java.lang.X"))
	u, _ := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", s.udpPort))
	fmt.Fprint(u, "<13>last packet")
	go func() { // like rsyslog: closes when the other side has closed
		b := make([]byte, 1)
		c.Read(b)
		c.Close()
	}()
	began := time.Now()
	s.Stop()
	if d := time.Since(began); d > 1500*time.Millisecond {
		t.Errorf("took %v", d)
	}
	k.wait(t, 20002)
}

// A sender with very many names must not slow down, and names that are gone do not stay in memory.
func TestManyNames(t *testing.T) {
	j := newJoiner(&Server{Loc: time.UTC, MaxEvent: 8 << 10}, "h")
	now := time.Now()
	for i := range 3 * maxNames {
		j.add(fmt.Appendf(nil, "<13>1 - h app%d - - - x", i), now)
		if i%100 == 0 {
			now = now.Add(quiet)
			j.expire(now)
			j.out = j.out[:0]
		}
	}
	if len(j.sources) > maxNames+100 || len(j.names) > maxNames+1 || len(j.open) > 200 {
		t.Fatal(len(j.sources), len(j.names), len(j.open))
	}
}

// Juniper and Check Point write everything into the fields of the header and no text. Windows agents write the number of the event there.
func TestFields(t *testing.T) {
	k := &sink{}
	s := start(t, k)
	now := time.Now()
	at := now.Add(-90 * time.Second).Truncate(time.Millisecond)
	zone, plain := at.Format(time.RFC3339Nano), at.Format("2006-01-02T15:04:05.000")
	for _, c := range []struct {
		in, app, logger string
		level           event.Level
		stamped         bool // the time comes from the message
		msg, body       string
	}{
		{"<134>1 " + zone + ` cp-gw CheckPoint 1234 - [action:"Drop"; src:"10.0.0.1"; dst:"8.8.8.8"; rule:"5"]`, "CheckPoint", "", event.Info, true, `[action:"Drop"; src:"10.0.0.1"; dst:"8.8.8.8"; rule:"5"]`, `[action:"Drop"; src:"10.0.0.1"; dst:"8.8.8.8"; rule:"5"]`},
		{"<134>1 " + strings.Replace(at.Format("2006-01-02T15:04:05"), "T", " ", 1) + ` cp-gw CheckPoint 1234 - [action:"Accept"; src:"10.0.0.1"]`, "CheckPoint", "", event.Info, false, `[action:"Accept"; src:"10.0.0.1"]`, `[action:"Accept"; src:"10.0.0.1"]`},
		{"<14>1 " + plain + ` srx1 RT_FLOW - RT_FLOW_SESSION_DENY [junos@2636.1.1.1.2.39 source-address="10.0.0.1" policy-name="deny-all"]`, "RT_FLOW", "RT_FLOW_SESSION_DENY", event.Info, false, `RT_FLOW_SESSION_DENY [junos@2636.1.1.1.2.39 source-address="10.0.0.1" policy-name="deny-all"]`, `RT_FLOW_SESSION_DENY [junos@2636.1.1.1.2.39 source-address="10.0.0.1" policy-name="deny-all"]`},
		{"<11>1 " + zone + ` srx1 RT_IDS - RT_SCREEN_TCP [junos@2636.1.1.1.2.39 attack-name="SYN flood!" action="drop"]`, "RT_IDS", "RT_SCREEN_TCP", event.Error, true, `RT_SCREEN_TCP [junos@2636.1.1.1.2.39 attack-name="SYN flood!" action="drop"]`, `RT_SCREEN_TCP [junos@2636.1.1.1.2.39 attack-name="SYN flood!" action="drop"]`},
		{"<165>1 " + zone + ` srx1 mgd 3046 UI_DBASE_LOGOUT_EVENT [junos@2636.1.1.1.2.18 username="regress"] User 'regress' exiting configuration mode`, "mgd", "UI_DBASE_LOGOUT_EVENT", event.Info, true, `UI_DBASE_LOGOUT_EVENT [junos@2636.1.1.1.2.18 username="regress"] User 'regress' exiting configuration mode`, "User 'regress' exiting configuration mode"},
		{"<11>1 " + zone + " DC1 Microsoft-Windows-Security-Auditing 720 - [NXLOG@14506 EventType=\"AUDIT_FAILURE\" EventID=\"4625\" PrivilegeList=\"A\r\n\t\t\tB\" TargetUserName=\"ნიკა\"] An account failed to log on. Subject: -", "Microsoft-Windows-Security-Auditing", "EventID 4625", event.Error, true, `[NXLOG@14506 EventType="AUDIT_FAILURE" EventID="4625" PrivilegeList="A B" TargetUserName="ნიკა"] An account failed to log on. Subject: -`, "An account failed to log on. Subject: -"},
		{"<134>1 " + zone + ` web1 pay - - [mdc@18060 user="7" password="Hunter2!"] ` + jboss("ERROR", "payment failed"), "pay", "ge.app.Pay", event.Error, true, "", "payment failed"},
		{"<134>1 " + zone + ` web1 tool - - [timeQuality tzKnown="1" isSynced="0"] hello`, "tool", "", event.Info, true, "hello", "hello"},
	} {
		for _, network := range []string{"udp", "tcp"} {
			addr := s.tcp.String()
			if network == "udp" {
				addr = fmt.Sprintf("127.0.0.1:%d", s.udpPort)
			}
			n, err := net.Dial(network, addr)
			if err != nil {
				t.Fatal(err)
			}
			before := s.Lines.Load()
			in := c.in
			if network == "tcp" { // with its length in front, because it can have line ends inside
				in = fmt.Sprintf("%d %s", len(in), in)
			}
			fmt.Fprint(n, in)
			e := k.wait(t, 1)[0]
			n.Close()
			if e.App != c.app || e.Level != c.level || e.Logger != c.logger || c.msg != "" && e.Msg != c.msg || strings.Contains(e.Msg, "Hunter2") {
				t.Errorf("%s: %s %s %q\n%q", network, e.App, e.Level, e.Logger, e.Msg)
			}
			if u := utf16.Encode([]rune(e.Msg)); string(utf16.Decode(u[e.Body:])) != c.body {
				t.Errorf("%s: the text begins at %d: %q", network, e.Body, string(utf16.Decode(u[e.Body:])))
			}
			if got, want := s.Lines.Load()-before, int64(1+strings.Count(c.in, "\n")); got != want {
				t.Errorf("%s: %d lines, want %d", network, got, want)
			}
			if got := time.UnixMilli(e.TS).Sub(at).Abs() < 2*time.Second; got != (c.stamped && c.app != "pay") {
				t.Errorf("%s %s: the time is %v", network, c.app, time.UnixMilli(e.TS))
			}
		}
	}
}

func BenchmarkJoiner(b *testing.B) {
	now := time.Now()
	zone := now.Format(time.RFC3339Nano)
	for name, m := range map[string]string{
		"jboss":      line("jboss", jboss("INFO", "payment 15 accepted, amount 22 GEL, customer 1234567, answer after 15 ms")),
		"checkpoint": "<134>1 " + zone + ` gw1 CheckPoint 13752 - [action:"Drop"; flags:"150784"; ifdir:"inbound"; logid:"160571424"; loguid:"{0x5ab27965,0x0,0x5b20a8c0,0x7d5707b6}"; origin:"192.168.32.91"; originsicname:"CN=GW91,O=Domain2_Server..cuggd3"; __policy_id_tag:"product=VPN-1 & FireWall-1[db_tag={A8A4FD06-D819-BC43-8607-833A6D14E3A2};mgmt=mgmt-example;date=1617956749;policy_name=MyPolicy\]"; dst:"198.51.100.211"; src:"10.0.0.15"; service:"443"; s_port:"51234"]`,
		"juniper":    "<14>1 " + zone + ` srx1 RT_FLOW - RT_FLOW_SESSION_DENY [junos@2636.1.1.1.2.39 source-address="10.0.0.1" source-port="3000" destination-address="8.8.8.8" destination-port="53" service-name="junos-dns-udp" protocol-id="17" policy-name="deny-all" source-zone-name="trust" destination-zone-name="untrust" application="UNKNOWN" username="N/A"]`,
		"windows":    "<11>1 " + zone + ` DC1 Microsoft-Windows-Security-Auditing 720 - [NXLOG@14506 EventType="AUDIT_FAILURE" EventID="4625" Channel="Security" TargetUserName="ADMINISTRATOR" Status="0xc000006d" IpAddress="10.0.7.5"] An account failed to log on.` + "\r\n\r\nSubject:\r\n\tSecurity ID:\t\tS-1-0-0\r\n\tAccount Name:\t\t-",
	} {
		b.Run(name, func(b *testing.B) {
			s := &Server{Loc: time.UTC, MaxEvent: 512 << 10, Mask: true, AppOf: func(string) string { return "" }}
			j := newJoiner(s, "10.0.0.1")
			b.SetBytes(int64(len(m)))
			b.ReportAllocs()
			for b.Loop() {
				j.add([]byte(m), now)
				j.out = j.out[:0]
			}
		})
	}
}
