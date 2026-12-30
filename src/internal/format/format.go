// Package format understands the text of a log line: its time, level, logger, and whether it continues the line before it.
package format

import (
	"bytes"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"logd/internal/event"
)

type Kind uint8

const (
	Plain  Kind = iota // nothing known
	App                // starts with a time: JBoss, Spring Boot, log4j, logback, nginx error log ...
	Access             // web server access log
	Device             // network device
)

// Line is what Parse found. Zero values mean "not there".
type Line struct {
	Kind     Kind
	TS       int64 // unix ms
	Level    event.Level
	HasLevel bool
	Logger   []byte
	Body     int    // offset of the text after time, level, logger and thread
	App      []byte // only for devices that do not name themselves
}

func digit(c byte) bool { return c >= '0' && c <= '9' }
func two(b []byte) int  { return int(b[0]-'0')*10 + int(b[1]-'0') }
func digits(b []byte) bool {
	for _, c := range b {
		if !digit(c) {
			return false
		}
	}
	return true
}

// Stamp reads a time at the start of b. n is the length of what was read, 0 if there is no time.
// now helps with lines that only have a clock time.
func Stamp(b []byte, now time.Time, loc *time.Location) (ms int64, n int) {
	i := 0
	if len(b) > 0 && b[0] == '[' {
		i = 1
	}
	s := b[i:]
	var y, mo, d int
	switch {
	case len(s) >= 19 && (s[4] == '-' && s[7] == '-' || s[4] == '/' && s[7] == '/') && (s[10] == ' ' || s[10] == 'T') && digits(s[:4]) && digits(s[5:7]) && digits(s[8:10]):
		y, mo, d = two(s)*100+two(s[2:]), two(s[5:]), two(s[8:])
		s, i = s[11:], i+11
	case len(s) >= 12 && s[2] == ':' && s[5] == ':' && (s[8] == ',' || s[8] == '.') && digits(s[9:12]):
		// JBoss EAP 6 writes only the clock
	case len(s) >= 20 && s[2] == '-' && s[6] == '-' && s[11] == ' ' && digits(s[:2]) && digits(s[7:11]): // Tomcat: 28-Dec-2026 21:50:12.123
		y, mo, d = two(s[7:])*100+two(s[9:]), int(monthOf[string(s[3:6])]), two(s)
		s, i = s[12:], i+12
	case i == 1 && len(s) >= 24 && s[3] == ' ' && s[7] == ' ' && s[10] == ' ' && s[13] == ':': // Apache: [Mon Dec 28 21:50:12.123456 2026]
		e := bytes.IndexByte(s, ']')
		if e < 24 || e > 32 || !digits(s[e-4:e]) || !digits(bytes.TrimLeft(s[8:10], " ")) {
			return 0, 0
		}
		t, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", string(s[:19])+string(s[e-5:e]), loc)
		if err != nil {
			return 0, 0
		}
		if s[19] == '.' && digit(s[20]) && digit(s[21]) && digit(s[22]) {
			t = t.Add(time.Duration(int(s[20]-'0')*100+two(s[21:])) * time.Millisecond)
		}
		return t.UnixMilli(), e + 2
	default:
		return 0, 0
	}
	if len(s) < 8 || s[2] != ':' || s[5] != ':' || !digits(s[:2]) || !digits(s[3:5]) || !digits(s[6:8]) {
		return 0, 0
	}
	h, mi, sec := two(s), two(s[3:]), two(s[6:])
	if h > 23 || mi > 59 || sec > 60 || y != 0 && (mo < 1 || mo > 12 || d < 1 || d > 31) {
		return 0, 0
	}
	s, i = s[8:], i+8
	frac := 0
	if len(s) > 1 && (s[0] == ',' || s[0] == '.') && digit(s[1]) {
		k, mul := 1, 100
		for k < len(s) && digit(s[k]) {
			frac += int(s[k]-'0') * mul
			mul /= 10
			k++
		}
		s, i = s[k:], i+k
	}
	if len(s) > 0 && s[0] == 'Z' {
		loc = time.UTC
		s, i = s[1:], i+1
	} else if len(s) >= 5 && (s[0] == '+' || s[0] == '-') && digits(s[1:3]) {
		off, k := two(s[1:])*3600, 3
		if s[3] == ':' {
			k = 4
		}
		if len(s) >= k+2 && digits(s[k:k+2]) {
			off += two(s[k:]) * 60
			if s[0] == '-' {
				off = -off
			}
			loc = time.FixedZone("", off)
			s, i = s[k+2:], i+k+2
		}
	}
	if len(s) > 0 && s[0] == ']' {
		i++
	}
	if y == 0 { // only a clock: today, or yesterday around midnight
		l := now.In(loc)
		t := time.Date(l.Year(), l.Month(), l.Day(), h, mi, sec, frac*1e6, loc)
		if t.Sub(now) > time.Hour {
			t = t.AddDate(0, 0, -1)
		}
		return t.UnixMilli(), i
	}
	return time.Date(y, time.Month(mo), d, h, mi, sec, frac*1e6, loc).UnixMilli(), i
}

// Parse looks at one line.
func Parse(b []byte, now time.Time, loc *time.Location) (l Line) {
	ms, n := Stamp(b, now, loc)
	if n > 0 {
		l.Kind, l.TS, l.Body = App, ms, n
		header(b, n, &l)
		return l
	}
	if access(b, &l) {
		return l
	}
	if device(b, now, loc, &l) {
		return l
	}
	if len(b) > 0 && b[0] == '{' { // one JSON object per line
		for _, key := range []string{`"level":`, `"severity":`, `"log.level":`, `"Severity":`} {
			if lv, ok := event.ParseLevel(string(member(b, key))); ok {
				l.Level, l.HasLevel = lv, true
				break
			}
		}
		if id := member(b, `"EventID":`); len(id) > 0 && len(id) <= 10 { // NXLog on Windows
			l.App, l.Logger = member(b, `"SourceName":`), append([]byte("EventID "), id...)
		}
		return l
	}
	// "ERROR: text", "[error] text", "level=error ..."
	if lv, end, ok := levelAt(b, 0); ok {
		l.Level, l.HasLevel, l.Body = lv, true, spaces(b, end)
	} else if v := value(b, "level"); v != nil {
		if lv, ok := event.ParseLevel(string(v)); ok {
			l.Level, l.HasLevel = lv, true
		}
	}
	return l
}

// member returns the value that follows a key in JSON, as far as it needs no decoding.
func member(b []byte, key string) []byte {
	i := bytes.Index(b, []byte(key))
	if i < 0 {
		return nil
	}
	v := bytes.TrimLeft(b[i+len(key):], " ")
	end := `,}`
	if len(v) > 0 && v[0] == '"' {
		v, end = v[1:], `"\`
	}
	return v[:max(0, bytes.IndexAny(v, end))]
}

func spaces(b []byte, i int) int {
	for i < len(b) && b[i] == ' ' {
		i++
	}
	return i
}

// levelAt reads a level name at position i: INFO, [error], WARN:
func levelAt(b []byte, i int) (event.Level, int, bool) {
	start, open := i, false
	if i < len(b) && b[i] == '[' {
		i, open = i+1, true
	}
	j := i
	for j < len(b) && j-i < 14 && (b[j] >= 'A' && b[j] <= 'Z' || b[j] >= 'a' && b[j] <= 'z') {
		j++
	}
	if open && j < len(b) && b[j] == ':' { // Apache: [core:error]
		i = j + 1
		for j = i; j < len(b) && b[j] >= 'a' && b[j] <= 'z'; j++ {
		}
	}
	if j-i < 3 || j-i > 13 {
		return 0, start, false
	}
	// without brackets only capital letters count, "info" may be the first word of a sentence
	if !open && !(b[i] <= 'Z' && b[i+1] <= 'Z') {
		return 0, start, false
	}
	lv, ok := event.ParseLevel(string(b[i:j]))
	if !ok {
		return 0, start, false
	}
	for j < len(b) && b[j] == ' ' && open {
		j++
	}
	if open {
		if j >= len(b) || b[j] != ']' {
			return 0, start, false
		}
		j++
	} else if j < len(b) && b[j] != ' ' && b[j] != ':' && b[j] != '\t' && b[j] != '|' {
		return 0, start, false
	}
	if j < len(b) && b[j] == ':' {
		j++
	}
	return lv, j, true
}

// header reads what stands between the time and the text:
//
//	INFO  [org.jboss.as] (default task-1) text              JBoss, WildFly
//	 INFO 4242 --- [app] [nio-8080-exec-1] o.s.web.X : text   Spring Boot
//	[main] ERROR com.app.Dao - text                          logback, log4j
//	[error] 77#0: *5 text                                    nginx error log
func header(b []byte, n int, l *Line) {
	i := spaces(b, n)
	lv, j, ok := levelAt(b, i)
	if !ok { // the level may follow a thread or a name, but not deep inside the text
		for k, words := i, 0; k < len(b) && k < i+90 && words < 5; words++ {
			if b[k] == '[' || b[k] == '(' {
				if e := bytes.IndexByte(b[k:], b[k]+2-boolByte(b[k] == '(')); e > 0 && e < 80 {
					if lv, j, ok = levelAt(b, k); ok {
						break
					}
					k = spaces(b, k+e+1)
					continue
				}
			}
			if lv, j, ok = levelAt(b, k); ok {
				break
			}
			if p := bytes.IndexByte(b[k:min(len(b), k+90)], '.'); p > 0 { // Laravel: "production.ERROR: text"
				if lv, j, ok = levelAt(b, k+p+1); ok && bytes.IndexByte(b[k:k+p], ' ') < 0 {
					break
				}
				ok = false
			}
			e := bytes.IndexByte(b[k:], ' ')
			if e < 0 {
				break
			}
			k = spaces(b, k+e)
		}
	}
	if !ok {
		l.Body = i
		return
	}
	l.Level, l.HasLevel = lv, true
	i = spaces(b, j)
	l.Body = i

	if i < len(b) && b[i] == '[' {
		if e := bytes.IndexByte(b[i:], ']'); e > 1 && e < 200 {
			in, k := b[i+1:i+e], spaces(b, i+e+1)
			if k < len(b) && b[k] == '(' && nameLike(in) { // JBoss: [logger] (thread) text
				if p := closing(b[k:]); p > 0 {
					l.Logger, l.Body = in, spaces(b, k+p+1)
					return
				}
			}
			if !logger(b, k, l) && nameLike(in) && bytes.IndexByte(in, '.') > 0 {
				l.Logger, l.Body = in, k
			}
			return
		}
	}
	if k := i + number(b[i:]); k > i && bytes.HasPrefix(b[spaces(b, k):], []byte("--- ")) { // Spring Boot: pid --- [app] [thread] logger : text
		k = spaces(b, k) + 4
		for k < len(b) && b[k] == '[' {
			e := bytes.IndexByte(b[k:], ']')
			if e < 0 {
				break
			}
			k = spaces(b, k+e+1)
		}
		if e := bytes.Index(b[k:], []byte(" : ")); e > 0 && e < 200 {
			l.Logger, l.Body = bytes.TrimRight(b[k:k+e], " "), k+e+3
		}
		return
	}
	logger(b, i, l)
}

// logger reads "com.app.Dao - text" (logback, log4j) and "org.apache.catalina.startup.Catalina.start text" (Tomcat) at position i.
func logger(b []byte, i int, l *Line) bool {
	e := bytes.IndexByte(b[i:min(len(b), i+200)], ' ')
	if e <= 0 {
		return false
	}
	name, k := b[i:i+e], spaces(b, i+e)
	if !nameLike(name) || name[len(name)-1] == ':' {
		return false
	}
	if bytes.HasPrefix(b[k:], []byte("- ")) && bytes.IndexByte(name, '.') > 0 {
		l.Logger, l.Body = name, k+2
		return true
	}
	if bytes.Count(name, []byte(".")) >= 2 && !digit(name[0]) {
		l.Logger, l.Body = name, k
		return true
	}
	return false
}

func boolByte(v bool) byte {
	if v {
		return 1
	}
	return 0
}

func number(b []byte) int {
	n := 0
	for n < len(b) && digit(b[n]) {
		n++
	}
	return n
}

// closing finds the end of "(...)", also when the thread name has brackets inside.
func closing(b []byte) int {
	depth := 0
	for i := 0; i < len(b) && i < 200; i++ {
		switch b[i] {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

func nameLike(b []byte) bool {
	if len(b) == 0 || len(b) > 200 {
		return false
	}
	for _, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || digit(c) || c == '.' || c == '_' || c == '$' || c == '-' || c == '/' || c == ':') {
			return false
		}
	}
	return true
}

var monthOf = map[string]time.Month{"Jan": 1, "Feb": 2, "Mar": 3, "Apr": 4, "May": 5, "Jun": 6, "Jul": 7, "Aug": 8, "Sep": 9, "Oct": 10, "Nov": 11, "Dec": 12}

// access reads the common and combined formats of nginx and Apache:
// 10.1.2.3 - user [28/Dec/2026:21:50:12 +0400] "GET /x HTTP/1.1" 200 512 ...
func access(b []byte, l *Line) bool {
	i := bytes.IndexByte(b, '[')
	if i < 6 || i > 300 || len(b) < i+30 || b[i+27] != ']' || b[i+3] != '/' || b[i+7] != '/' || b[i+12] != ':' {
		return false
	}
	t := b[i+1 : i+27] // 28/Dec/2026:21:50:12 +0400
	mo, ok := monthOf[string(t[3:6])]
	if !ok || !digits(t[:2]) || !digits(t[7:11]) || !digits(t[12:14]) || !digits(t[15:17]) || !digits(t[18:20]) || !digits(t[22:26]) {
		return false
	}
	off := two(t[22:])*3600 + two(t[24:])*60
	if t[21] == '-' {
		off = -off
	}
	l.TS = time.Date(two(t[7:])*100+two(t[9:]), mo, two(t), two(t[12:]), two(t[15:]), two(t[18:]), 0, time.UTC).Add(-time.Duration(off) * time.Second).UnixMilli()
	l.Kind, l.Level, l.HasLevel = Access, event.Info, true
	r := b[i+28:]
	if q := bytes.Index(r, []byte(`" `)); q > 0 && len(r) >= q+5 && digits(r[q+2:q+5]) {
		switch r[q+2] {
		case '5':
			l.Level = event.Error
		case '4':
			l.Level = event.Warn
		}
	}
	return true
}

var cisco, fortigate, snare = []byte("cisco"), []byte("fortigate"), []byte("MSWinEventLog\t")

// device knows switches and firewalls that send no program name, and an agent for Windows that does the same.
func device(b []byte, now time.Time, loc *time.Location, l *Line) bool {
	if i := bytes.IndexByte(b, '%'); i >= 0 && i < 120 { // Cisco: %LINEPROTO-5-UPDOWN: text
		if j := bytes.IndexByte(b[i:], ':'); j > 5 && j < 80 {
			name := b[i+1 : i+j]
			if k := bytes.IndexByte(name, '-'); k > 0 {
				for x := k; x+2 < len(name); x++ {
					if name[x] == '-' && name[x+1] >= '0' && name[x+1] <= '7' && name[x+2] == '-' && upper(name[:x]) && upper(name[x+3:]) {
						l.Kind, l.App, l.Level, l.HasLevel, l.Logger, l.Body = Device, cisco, event.FromSeverity(name[x+1]-'0'), true, name[:x], i
						return true
					}
				}
			}
		}
	}
	if bytes.Contains(b[:min(len(b), 300)], []byte("devname=")) && bytes.Contains(b[:min(len(b), 400)], []byte("logid=")) { // FortiGate
		l.Kind, l.App = Device, fortigate
		if v := value(b, "level"); v != nil {
			l.Level, l.HasLevel = event.ParseLevel(string(v))
		}
		if d, t := value(b, "date"), value(b, "time"); len(d) == 10 && len(t) >= 8 {
			if ms, n := Stamp(append(append(append(make([]byte, 0, 32), d...), ' '), t...), now, loc); n > 0 {
				l.TS = ms
			}
		}
		return true
	}
	if bytes.HasPrefix(b, snare) {
		// criticality, log, counter, time, event ID, source, user, SID type, event type, computer, category, data, text
		var f [12][]byte
		at := len(snare)
		for i := range f {
			j := bytes.IndexByte(b[at:], '\t')
			if j < 0 {
				return false
			}
			f[i], at = b[at:at+j], at+j+1
		}
		l.Kind, l.App, l.Logger, l.Body = Device, f[5], append([]byte("EventID "), f[4]...), at
		if t, err := time.ParseInLocation(time.ANSIC, string(f[3]), loc); err == nil {
			l.TS = t.UnixMilli()
		}
		if bytes.Equal(f[8], []byte("Failure Audit")) {
			l.Level, l.HasLevel = event.Error, true
		} else if bytes.Equal(f[8], []byte("Success Audit")) {
			l.Level, l.HasLevel = event.Info, true
		} else {
			l.Level, l.HasLevel = event.ParseLevel(string(f[8]))
		}
		return true
	}
	return false
}

func upper(b []byte) bool {
	for _, c := range b {
		if !(c >= 'A' && c <= 'Z' || digit(c) || c == '_' || c == '-') {
			return false
		}
	}
	return len(b) > 0
}

// value returns v from key=v or key="v" when key is a whole word.
func value(b []byte, key string) []byte {
	for at := 0; ; {
		i := bytes.Index(b[at:], []byte(key+"="))
		if i < 0 {
			return nil
		}
		i += at
		at = i + len(key) + 1
		if i > 0 && b[i-1] != ' ' && b[i-1] != ',' && b[i-1] != '|' {
			continue
		}
		v := b[at:]
		if len(v) > 0 && v[0] == '"' {
			if j := bytes.IndexByte(v[1:], '"'); j >= 0 {
				return v[1 : 1+j]
			}
			return nil
		}
		if j := bytes.IndexAny(v, " ,"); j >= 0 {
			v = v[:j]
		}
		return v
	}
}

// Trace tells whether a line can only be the continuation of an earlier one: a Java stack trace.
func Trace(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	if b[0] == '\t' || b[0] == ' ' {
		t := bytes.TrimLeft(b, " \t")
		return bytes.HasPrefix(t, []byte("at ")) || bytes.HasPrefix(t, []byte("... ")) || bytes.HasPrefix(t, []byte("Suppressed: ")) || bytes.HasPrefix(t, []byte("Caused by: "))
	}
	if bytes.HasPrefix(b, []byte("Caused by: ")) {
		return true
	}
	// "java.lang.IllegalStateException: text"
	i := bytes.IndexAny(b, ": ")
	if i < 0 {
		i = len(b)
	}
	w := b[:i]
	return bytes.IndexByte(w, '.') > 0 && nameLike(w) && (bytes.HasSuffix(w, []byte("Exception")) || bytes.HasSuffix(w, []byte("Error")))
}

// Units counts b as JavaScript does.
func Units(b []byte) int {
	n := 0
	for i := 0; i < len(b); {
		if b[i] < utf8.RuneSelf {
			i++
			n++
			continue
		}
		r, w := utf8.DecodeRune(b[i:])
		n += max(1, utf16.RuneLen(r))
		i += w
	}
	return n
}

// Plainer removes terminal colours, which some applications also write into files.
func Plainer(b []byte) []byte {
	i := bytes.IndexByte(b, 0x1b)
	if i < 0 {
		return b
	}
	out := append(make([]byte, 0, len(b)), b[:i]...)
	for i < len(b) {
		if b[i] == 0x1b && i+1 < len(b) && b[i+1] == '[' {
			j := i + 2
			for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
				j++
			}
			i = j + 1
			continue
		}
		out = append(out, b[i])
		i++
	}
	return out
}
