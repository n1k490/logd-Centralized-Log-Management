package syslog

import (
	"bytes"
	"io"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	ts := time.Date(2026, 12, 28, 21, 50, 1, 123456000, time.FixedZone("", 4*3600)).UnixMilli()
	for _, c := range []struct {
		name, in  string
		fac, sev  uint8
		ts        int64
		host, app string
		text      string
	}{
		{"rsyslog 5424", "<173>1 2026-12-28T21:50:01.123456+04:00 app-01 jboss - - - 2026-12-28 21:50:01,120 INFO  [x] (t) hi", 21, 5, ts, "app-01", "jboss", "2026-12-28 21:50:01,120 INFO  [x] (t) hi"},
		{"stack trace line keeps its tab", "<173>1 2026-12-28T21:50:01.123456+04:00 app-01 jboss - - - \tat a.b.C", 21, 5, ts, "app-01", "jboss", "\tat a.b.C"},
		{"structured data", `<13>1 - h app 12 id [a@1 x="q \"]\" z"][b y="1"] text`, 1, 5, 0, "h", "app", "text"},
		{"bom", "<13>1 - h app - - - \xef\xbb\xbfტექსტი", 1, 5, 0, "h", "app", "ტექსტი"},
		{"no text", "<13>1 - h app - - -", 1, 5, 0, "h", "app", ""},
		{"nil fields", "<13>1 - - - - - - x", 1, 5, 0, "", "", "x"},
		{"classic", "<86>Dec 28 21:50:01 web01 sshd[2211]: Failed password", 10, 6, 0, "web01", "sshd", "Failed password"},
		{"classic without host", "<86>Dec 28 21:50:01 sshd[2211]: Failed password", 10, 6, 0, "", "sshd", "Failed password"},
		{"classic, one-digit day", "<30>Dec  8 01:50:01 web01 systemd: Started", 3, 6, 0, "web01", "systemd", "Started"},
		{"rsyslog forward format", "<13>2026-12-28T21:50:01.123456+04:00 web01 my-app: hi", 1, 5, ts, "web01", "my-app", "hi"},
		{"hp switch", "<14>Dec 28 21:50:01 10.0.0.2 00076 ports: port 5 is now on-line", 1, 6, 0, "10.0.0.2", "", "00076 ports: port 5 is now on-line"},
		{"cisco", "<189>1245: *Mar  1 18:46:11.123: %SYS-5-X: text", 23, 5, 0, "", "", "1245: *Mar  1 18:46:11.123: %SYS-5-X: text"},
		{"fortigate", `<134>date=2026-12-28 time=21:50:02 devname="FG"`, 16, 6, 0, "", "", `date=2026-12-28 time=21:50:02 devname="FG"`},
		{"tag only", "<13>backup: done", 1, 5, 0, "", "backup", "done"},
		{"a level is no tag", "<13>ERROR: disk", 1, 5, 0, "", "", "ERROR: disk"},
		{"a class is no tag", "<13>java.lang.X: y", 1, 5, 0, "", "", "java.lang.X: y"},
		{"no priority", "hello world", 1, 5, 0, "", "", "hello world"},
		{"wrong priority", "<999>hello", 1, 5, 0, "", "", "<999>hello"},
		{"empty", "", 1, 5, 0, "", "", ""},
		{"clock is no tag", "<13>10:15:20 x", 1, 5, 0, "", "", "10:15:20 x"},
	} {
		h, text := Parse([]byte(c.in))
		if h.Facility != c.fac || h.Severity != c.sev || h.Time != c.ts || string(h.Hostname) != c.host || string(h.App) != c.app || string(text) != c.text {
			t.Errorf("%s: got fac=%d sev=%d ts=%d host=%q app=%q text=%q", c.name, h.Facility, h.Severity, h.Time, h.Hostname, h.App, text)
		}
	}
}

// What devices and agents put into the fields before the text, or instead of it. The samples are from their documentation and from users.
func TestFields(t *testing.T) {
	const cp = `flags:"150784"; ifdir:"inbound"; loguid:"{0x5ab27965,0x0,0x5b20a8c0,0x7d5707b6}"; originsicname:"CN=GW91,O=Domain2_Server..cuggd3"; `
	const policy = `__policy_id_tag:"product=VPN-1 & FireWall-1[db_tag={A8A4FD06-D819-BC43-8607-833A6D14E3A2};mgmt=mgmt-example;date=1617956749;policy_name=MyPolicy\]"`
	for _, c := range []struct {
		name, in      string
		zone          bool // the time says of which zone it is
		host, app, id string
		data, text    string
	}{
		{"check point", `<134>1 2025-11-29T00:00:00Z gw1 CheckPoint 12498 - [action:"Drop"; ` + cp + policy + `; dst:"198.51.100.211"]`, true, "gw1", "CheckPoint", "", `[action:"Drop"; ` + cp + policy + `; dst:"198.51.100.211"]`, ""},
		{"check point, older", `<134>1 2018-03-21 17:25:25 MDS-72 CheckPoint 13752 - [action:"Update"; ` + cp + `]`, false, "MDS-72", "CheckPoint", "", `[action:"Update"; ` + cp + `]`, ""},
		{"check point, a quote too much", `<134>1 2025-11-29T00:00:00Z gw1 CheckPoint 1 - [a:"it"s"; b:"[x]"; c:"d"]`, true, "gw1", "CheckPoint", "", "", `[a:"it"s"; b:"[x]"; c:"d"]`},
		{"check point, cut off", `<134>1 2025-11-29T00:00:00Z gw1 CheckPoint 1 - [action:"Drop"; src:"10.0`, true, "gw1", "CheckPoint", "", "", `[action:"Drop"; src:"10.0`},
		{"juniper, security log", `<23>1 2013-08-27T07:08:01.366 SRX3600A RT_FLOW - RT_FLOW_SESSION_CREATE_LS [junos@2636.1.1.1.2.26 logical-system-name="test-lsys" source-address="10.10.10.100" username="N/A"]`, false, "SRX3600A", "RT_FLOW", "RT_FLOW_SESSION_CREATE_LS", `[junos@2636.1.1.1.2.26 logical-system-name="test-lsys" source-address="10.10.10.100" username="N/A"]`, ""},
		{"juniper, system log", `<165>1 2007-02-15T09:17:15.719Z router1 mgd 3046 UI_DBASE_LOGOUT_EVENT [junos@2636.1.1.1.2.18 username="regress"] User 'regress' exiting configuration mode`, true, "router1", "mgd", "UI_DBASE_LOGOUT_EVENT", `[junos@2636.1.1.1.2.18 username="regress"]`, "User 'regress' exiting configuration mode"},
		{"nxlog, line ends in a value", "<14>1 2023-10-18T16:23:21.669254-04:00 PC1 Microsoft-Windows-Security-Auditing 952 - [NXLOG@14506 EventID=\"4672\" PrivilegeList=\"SeAssignPrimaryTokenPrivilege\r\n\t\t\tSeTcbPrivilege\r\n\t\t\tSeSecurityPrivilege\" Channel=\"Security\"] Special privileges assigned", true, "PC1", "Microsoft-Windows-Security-Auditing", "", `[NXLOG@14506 EventID="4672" PrivilegeList="SeAssignPrimaryTokenPrivilege SeTcbPrivilege SeSecurityPrivilege" Channel="Security"]`, "Special privileges assigned"},
		{"logger", `<13>1 2026-12-28T21:50:01+04:00 h app - - [timeQuality tzKnown="1" isSynced="1" syncAccuracy="3215"] hi`, true, "h", "app", "", "", "hi"},
		{"syslog-ng", `<13>1 2026-12-28T21:50:01+04:00 h app - - [meta sequenceId="29"][x@1 a="b"][origin ip="10.0.0.1"][y@1 c="d"] hi`, true, "h", "app", "", `[x@1 a="b"][y@1 c="d"]`, "hi"},
		{"only a kind", "<13>1 2026-12-28T21:50:01+04:00 h app - ID47 - hi", true, "h", "app", "ID47", "", "hi"},
		{"no structured data", "<40>1 2012-11-30T06:45:29+00:00 host app web.3 - State changed from starting to up", true, "host", "app", "", "", "web.3 - State changed from starting to up"},
		{"no fields at all", "<14>1 2026-12-28T21:50:01+04:00 h app The disk -1 is full", true, "h", "app", "", "", "The disk -1 is full"},
		{"an empty name", `<13>1 2012-01-01T16:15:52.873750Z  - - - [NXLOG@14506 TestField="test value"] test message`, true, "", "", "", `[NXLOG@14506 TestField="test value"]`, "test message"},
		{"a bracket in the text", "<13>1 2026-12-28T21:50:01+04:00 h app - - - [x] hi", true, "h", "app", "", "", "[x] hi"},
		{"the year after the time", "<187>Dec 30 19:38:01 2026 SW-HPE %%10IFNET/3/LINK_UPDOWN: GigabitEthernet1/0/1 link status is DOWN.", false, "SW-HPE", "", "", "", "%%10IFNET/3/LINK_UPDOWN: GigabitEthernet1/0/1 link status is DOWN."},
		{"aruba", "<140>Dec 30 19:38:01 2026 aruba7005 authmgr[3856]: <522008> ok", false, "aruba7005", "authmgr", "", "", "<522008> ok"},
	} {
		h, text := Parse([]byte(c.in))
		if (h.Time != 0) != c.zone || string(h.Hostname) != c.host || string(h.App) != c.app || string(h.ID) != c.id || string(h.Data) != c.data || string(text) != c.text {
			t.Errorf("%s: got ts=%d host=%q app=%q id=%q\ndata %q\ntext %q", c.name, h.Time, h.Hostname, h.App, h.ID, h.Data, text)
		}
	}
	d := []byte(`[NXLOG@14506 Keywords="1" EventID="4625" X-EventID="7" Last="z`)
	for name, want := range map[string]string{"EventID": "4625", "Keywords": "1", "Event": "", "Last": ""} {
		if got := string(Param(d, name)); got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// Whatever comes: every word after the names of the header must arrive somewhere. A collector may not lose anything.
func FuzzNothingLost(f *testing.F) {
	f.Add(`[a@1 x="1"] text`)
	f.Add(`[action:"Drop"; b:"c\]"] `)
	f.Add(`- `)
	f.Add(`[a][b] [c`)
	f.Fuzz(func(t *testing.T, s string) {
		if strings.Contains(s, "[timeQuality") || strings.Contains(s, "[meta") || strings.Contains(s, "[origin") {
			return
		}
		h, text := Parse([]byte("<13>1 2026-12-28T21:50:01Z h app 1 ID " + s))
		squeeze := func(s string) string {
			return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(" \r\n\t\v\f\u0085\u00a0\ufeff", r) || r > 0x1000 }), "")
		}
		want := "ID" + s
		switch {
		case s == "-" || strings.HasPrefix(s, "- "):
			want = "ID" + s[1:]
		case s != "" && s[0] != '[': // the words are the text
			want = "1ID" + s
		}
		if got := string(h.ID) + string(h.Data) + string(text); string(h.App) != "app" || squeeze(got) != squeeze(want) {
			t.Fatalf("%q became %q + %q + %q", s, h.ID, h.Data, text)
		}
	})
}

// slow gives the reader the data in small random pieces, like a network does.
type slow struct {
	b []byte
	r *rand.Rand
}

func (s *slow) Read(p []byte) (int, error) {
	if len(s.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s.b[:min(len(s.b), 1+s.r.Intn(40))])
	s.b = s.b[n:]
	return n, nil
}

func all(t *testing.T, in string, max int) (out []string, cut int) {
	t.Helper()
	r := NewReader(&slow{[]byte(in), rand.New(rand.NewSource(int64(len(in))))}, max)
	for {
		m, err := r.Next()
		if err == io.EOF {
			return out, r.Cut
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(m))
	}
}

func TestReader(t *testing.T) {
	join := func(s ...string) string { return strings.Join(s, "|") }
	for _, c := range []struct{ name, in, want string }{
		{"lines", "<13>a\n<13>b\r\n\n<13>c\n", "<13>a|<13>b|<13>c"},
		{"last line without end", "<13>a\n<13>b", "<13>a|<13>b"},
		{"with lengths", "5 <13>a9 <13>b\nc\nd5 <13>e", "<13>a|<13>b\nc\nd|<13>e"},
		{"mixed", "<13>a\n5 <13>b<13>c\n", "<13>a|<13>b|<13>c"},
		{"digits are text", "2026-12-28 x\n12 apples\n1\n", "2026-12-28 x|12 apples|1"},
		{"length with line end", "6 <13>a\n5 <13>b", "<13>a|<13>b"},
	} {
		if got, _ := all(t, c.in, 1000); join(got...) != c.want {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	long := strings.Repeat("x", 500000)
	got, cut := all(t, "<13>a\n"+long+"\n<13>b\n", 100000)
	if len(got) != 3 || len(got[1]) != 100000 || got[2] != "<13>b" || cut != 1 {
		t.Errorf("long line: %d messages, cut %d", len(got), cut)
	}
}

func FuzzReader(f *testing.F) {
	f.Add([]byte("5 <13>a\n<13>1 - h a - - [x] m\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		r := NewReader(bytes.NewReader(b), 64)
		for {
			m, err := r.Next()
			if err != nil {
				return
			}
			if len(m) > 128<<10 {
				t.Fatal("too long")
			}
			Parse(m)
		}
	})
}

func BenchmarkRead(b *testing.B) {
	line := "<173>1 2026-12-28T21:50:01.123456+04:00 app-01 jboss - - - 2026-12-28 21:50:01,120 INFO  [org.jboss.Pay] (default task-3) request accepted requestId=8b9b1d64\n"
	data := []byte(strings.Repeat(line, 1000))
	b.SetBytes(int64(len(data)))
	for range b.N {
		r := NewReader(bytes.NewReader(data), 1<<20)
		for {
			m, err := r.Next()
			if err != nil {
				break
			}
			Parse(m)
		}
	}
}
