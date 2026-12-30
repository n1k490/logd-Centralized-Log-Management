package format

import (
	"testing"
	"time"

	"logd/internal/event"
)

func TestParse(t *testing.T) {
	tb := time.FixedZone("Asia/Tbilisi", 4*3600)
	now := time.Date(2026, 12, 28, 21, 50, 30, 0, tb)
	at := func(ms int) int64 { return time.Date(2026, 12, 28, 21, 50, 12, ms*1e6, tb).UnixMilli() }
	for _, c := range []struct {
		name, line string
		kind       Kind
		ts         int64
		level      event.Level
		has        bool
		logger     string
		text       string // what must follow Body
	}{
		{"jboss", "2026-12-28 21:50:12,123 INFO  [org.jboss.as.ejb3] (default task-12) WFLYEJB: started", App, at(123), event.Info, true, "org.jboss.as.ejb3", "WFLYEJB: started"},
		{"jboss thread with brackets", "2026-12-28 21:50:12,123 ERROR [ge.app.Pay] (ServerService Thread Pool -- 58 (x)) failed", App, at(123), event.Error, true, "ge.app.Pay", "failed"},
		{"jboss 6, clock only", "21:50:12,123 WARN  [org.jboss.X] (MSC service thread 1-2) slow", App, at(123), event.Warn, true, "org.jboss.X", "slow"},
		{"jboss empty text", "2026-12-28 21:50:12,123 INFO  [stdout] (default task-1) ", App, at(123), event.Info, true, "stdout", ""},
		{"jboss text with brackets", "2026-12-28 21:50:12,123 INFO  [stdout] (default task-1) (a) [b] - c", App, at(123), event.Info, true, "stdout", "(a) [b] - c"},
		{"spring 3", "2026-12-28T21:50:12.123+04:00  INFO 4242 --- [billing] [nio-8080-exec-3] g.a.b.InvoiceController : created id=5 : ok", App, at(123), event.Info, true, "g.a.b.InvoiceController", "created id=5 : ok"},
		{"spring 2", "2026-12-28 21:50:12.123  WARN 77 --- [           main] c.e.Demo                 : text", App, at(123), event.Warn, true, "c.e.Demo", "text"},
		{"spring utc", "2026-12-28T17:50:12.123Z ERROR 1 --- [nio-1] a.B : x", App, at(123), event.Error, true, "a.B", "x"},
		{"logback", "2026-12-28 21:50:12,123 [main] ERROR com.app.Dao - no row", App, at(123), event.Error, true, "com.app.Dao", "no row"},
		{"log4j", "2026-12-28 21:50:12,123 DEBUG [pool-1] com.app.Dao - row", App, at(123), event.Debug, true, "com.app.Dao", "row"},
		{"tomcat", "28-Dec-2026 21:50:12.123 INFO [main] org.apache.catalina.startup.Catalina.start Server startup in [99] ms", App, at(123), event.Info, true, "org.apache.catalina.startup.Catalina.start", "Server startup in [99] ms"},
		{"laravel", "[2026-12-28 21:50:12] production.ERROR: boom", App, at(0), event.Error, true, "", "boom"},
		{"nginx error", "2026/12/28 21:50:12 [error] 77#0: *5 connect() failed (111: refused)", App, at(0), event.Error, true, "", "77#0: *5 connect() failed (111: refused)"},
		{"apache error", "[Mon Dec 28 21:50:12.123456 2026] [core:error] [pid 7:tid 8] AH00124: limit", App, at(123), event.Error, true, "", "[pid 7:tid 8] AH00124: limit"},
		{"postgres", "2026-12-28 21:50:12.123 +04 [1234] ERROR:  relation \"x\" does not exist", App, at(123), event.Error, true, "", "relation \"x\" does not exist"},
		{"mysql", "2026-12-28T17:50:12.123456Z 0 [Warning] [MY-010068] [Server] CA certificate", App, at(123), event.Warn, true, "", "[MY-010068] [Server] CA certificate"},
		{"time without level", "2026-12-28 21:50:12 user nika logged in", App, at(0), event.Info, false, "", "user nika logged in"},
		{"level deep in the text does not count", "2026-12-28 21:50:12 the job of the night has finished without any ERROR", App, at(0), event.Info, false, "", "the job of the night has finished without any ERROR"},
		{"nginx access", `10.1.2.3 - - [28/Dec/2026:21:50:12 +0400] "GET /x HTTP/1.1" 200 5 "-" "curl"`, Access, at(0), event.Info, true, "", `10.1.2.3 - - [28/Dec/2026:21:50:12 +0400] "GET /x HTTP/1.1" 200 5 "-" "curl"`},
		{"access 404", `10.1.2.3 - nika [28/Dec/2026:17:50:12 +0000] "GET /x HTTP/1.1" 404 5`, Access, at(0), event.Warn, true, "", `10.1.2.3 - nika [28/Dec/2026:17:50:12 +0000] "GET /x HTTP/1.1" 404 5`},
		{"access 502", `10.1.2.3 - - [28/Dec/2026:21:50:12 +0400] "POST /x HTTP/1.1" 502 5`, Access, at(0), event.Error, true, "", `10.1.2.3 - - [28/Dec/2026:21:50:12 +0400] "POST /x HTTP/1.1" 502 5`},
		{"cisco", "1245: *Mar  1 18:46:11.123: %LINEPROTO-5-UPDOWN: Line protocol on Gi0/1, changed state to down", Device, 0, event.Info, true, "LINEPROTO", "%LINEPROTO-5-UPDOWN: Line protocol on Gi0/1, changed state to down"},
		{"cisco error", "%SYS-SW1-3-CPUHOG: Task ran too long", Device, 0, event.Error, true, "SYS-SW1", "%SYS-SW1-3-CPUHOG: Task ran too long"},
		{"fortigate", `date=2026-12-28 time=21:50:12 devname="FG" devid="F1" logid="0000000013" type="traffic" level="warning" action="deny"`, Device, at(0), event.Warn, true, "", `date=2026-12-28 time=21:50:12 devname="FG" devid="F1" logid="0000000013" type="traffic" level="warning" action="deny"`},
		{"json", `{"time":"x","level":"error","msg":"m"}`, Plain, 0, event.Error, true, "", `{"time":"x","level":"error","msg":"m"}`},
		{"json of nxlog", `{"EventTime":"2026-12-28 21:50:12","EventType":"AUDIT_FAILURE","SeverityValue":4,"Severity":"ERROR","EventID":4625,"SourceName":"Microsoft-Windows-Security-Auditing","Message":"An account failed to log on."}`, Plain, 0, event.Error, true, "EventID 4625", `{"EventTime":"2026-12-28 21:50:12","EventType":"AUDIT_FAILURE","SeverityValue":4,"Severity":"ERROR","EventID":4625,"SourceName":"Microsoft-Windows-Security-Auditing","Message":"An account failed to log on."}`},
		{"snare", "MSWinEventLog\t1\tSecurity\t32\tMon Dec 28 21:50:12 2026\t4625\tMicrosoft-Windows-Security-Auditing\tAndy\tUser\tFailure Audit\tMAIN\tLogon\t\tAn account failed to log on.\t7", Device, at(0), event.Error, true, "EventID 4625", "An account failed to log on.\t7"},
		{"snare, warning", "MSWinEventLog\t1\tSystem\t32\tMon Dec 28 21:50:12 2026\t36\tMicrosoft-Windows-Time-Service\tN/A\tN/A\tWarning\tMAIN\tNone\t\tThe time service has not synchronized.", Device, at(0), event.Warn, true, "EventID 36", "The time service has not synchronized."},
		{"snare, cut off", "MSWinEventLog\t1\tSystem\t32", Plain, 0, event.Info, false, "", "MSWinEventLog\t1\tSystem\t32"},
		{"plain level", "ERROR: disk", Plain, 0, event.Error, true, "", "disk"},
		{"key value", "a=1 level=warn msg=x", Plain, 0, event.Warn, true, "", "a=1 level=warn msg=x"},
		{"plain", "Error while reading info", Plain, 0, event.Info, false, "", "Error while reading info"},
		{"percent is not cisco", "disk 95% full - 5: ok", Plain, 0, event.Info, false, "", "disk 95% full - 5: ok"},
		{"georgian", "2026-12-28 21:50:12,123 WARN  [ge.app.Sms] (t-1) გაგზავნა გადაიდო", App, at(123), event.Warn, true, "ge.app.Sms", "გაგზავნა გადაიდო"},
		{"short", "x", Plain, 0, event.Info, false, "", "x"},
		{"empty", "", Plain, 0, event.Info, false, "", ""},
		{"only a time", "2026-12-28 21:50:12,123", App, at(123), event.Info, false, "", ""},
		{"wrong date", "2026-13-45 21:50:12 x", Plain, 0, event.Info, false, "", "2026-13-45 21:50:12 x"},
	} {
		l := Parse([]byte(c.line), now, tb)
		if l.Kind != c.kind || l.TS != c.ts || l.HasLevel != c.has || (c.has && l.Level != c.level) || string(l.Logger) != c.logger || c.line[l.Body:] != c.text {
			t.Errorf("%s:\n got kind=%d ts=%d(%d) level=%v(%v) logger=%q text=%q", c.name, l.Kind, l.TS, l.TS-c.ts, l.Level, l.HasLevel, l.Logger, c.line[l.Body:])
		}
	}
	for line, want := range map[string]string{
		"%SYS-5-CONFIG_I: x": "cisco", `date=2026-12-28 time=21:50:12 devname="FG" logid="1"`: "fortigate", "MSWinEventLog\t1\tSystem\t3\tx\t36\tDisk\t\t\t\t\t\t\tx": "Disk",
		`{"EventID": 7034, "SourceName": "Service Control Manager"}`: "Service Control Manager", `{"EventID":7034}`: "", `{"SourceName":"x"}`: "", `{"EventID":`: "",
	} {
		if l := Parse([]byte(line), now, tb); string(l.App) != want {
			t.Errorf("%s: application %q", line, l.App)
		}
	}
	// a clock that is ahead belongs to yesterday
	if ms, _ := Stamp([]byte("23:59:59,900 INFO"), time.Date(2026, 12, 29, 0, 0, 1, 0, tb), tb); ms != time.Date(2026, 12, 28, 23, 59, 59, 900e6, tb).UnixMilli() {
		t.Error("clock around midnight:", time.UnixMilli(ms).In(tb))
	}
}

func TestTrace(t *testing.T) {
	for s, want := range map[string]bool{
		"\tat a.b.C.d(C.java:5)": true, "    at a.b": true, "Caused by: java.lang.X: y": true, "\t... 31 more": true, "java.lang.NullPointerException": true, "org.x.DataAccessException: z": true, "    Suppressed: a.B": true,
		"at home": false, "Exception in handler": false, "GET /x": false, "": false, " leading space": false, "MyError: x": false,
	} {
		if Trace([]byte(s)) != want {
			t.Errorf("%q: got %v", s, !want)
		}
	}
}

func TestUnitsAndColours(t *testing.T) {
	if n := Units([]byte("aბ😀")); n != 4 {
		t.Error(n)
	}
	if s := string(Plainer([]byte("\x1b[32mINFO\x1b[0;39m ok"))); s != "INFO ok" {
		t.Errorf("%q", s)
	}
	if s := string(Plainer([]byte("cut \x1b["))); s != "cut " {
		t.Errorf("%q", s)
	}
}

func FuzzParse(f *testing.F) {
	f.Add("2026-12-28 21:50:12,123 INFO  [org.x] (default task-12) t")
	f.Add("[Mon Dec 28 21:50:12.12 2026] [core:error] x")
	f.Add("%SYS-5-A: x")
	f.Add(`{"level":"x`)
	f.Add(`{"EventID":4625,"SourceName":"a\\b"}`)
	f.Add("MSWinEventLog\t1\t2\t3\t4\t5\t6\t7\t8\t9\t10\t11\t12\t13")
	f.Fuzz(func(t *testing.T, s string) {
		l := Parse([]byte(s), time.Now(), time.UTC)
		if l.Body < 0 || l.Body > len(s) {
			t.Fatalf("Body %d of %d", l.Body, len(s))
		}
		Trace([]byte(s))
		Plainer([]byte(s))
		Units([]byte(s))
	})
}

func BenchmarkJBoss(b *testing.B) {
	line := []byte("2026-12-28 21:50:12,123 INFO  [org.jboss.as.ejb3.Payment] (default task-12) request accepted requestId=8b9b1d64-6828-8d78-65d8-b1379ad6e8eb")
	now := time.Now()
	loc, _ := time.LoadLocation("Asia/Tbilisi")
	for range b.N {
		Parse(line, now, loc)
	}
}
