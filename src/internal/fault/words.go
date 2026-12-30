// Package fault finds errors that are the same, although their numbers, names and times differ. It gives every kind of error
// a number of its own, remembers since when it is known, and counts how often it comes.
package fault

import (
	"strings"
	"unicode/utf8"
)

const (
	maxWords = 64 // of one error; the merging in groups.go counts places in 64 bits
	maxFirst = 44 // of them for the first line, the rest is for the message of the exception
	maxLong  = 100
	gap      = "…" // stands where the text is different every time
)

// word is one piece of a text: a word, or something that is different every time.
type word struct {
	from, to int
	hash     uint64 // 0: different every time
	text     string // what is shown, if it is not simply the piece itself
}

func (w *word) show(s string) string {
	switch {
	case w.hash == 0:
		return gap
	case w.text != "":
		return w.text
	}
	return s[w.from:w.to]
}

const (
	fnvStart = 14695981039346656037
	fnvPrime = 1099511628211
)

func hashOf(s string) uint64 {
	h := uint64(fnvStart)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * fnvPrime
	}
	return max(h, 1)
}

// split cuts a text into words. What is certainly different every time (numbers, times, ids, addresses) becomes a gap.
func split(s string, out []word, most int) []word {
	start := len(out)
	add := func(from, to int, w word) {
		w.from, w.to = from, to
		n := len(out)
		if w.hash != 0 {
			out = append(out, w)
			return
		}
		for n > start && calendar(s[out[n-1].from:out[n-1].to]) && near(s, out[n-1].to, w.from) { // Mon Dec 28
			n--
			w.from = out[n].from
		}
		if n > start && out[n-1].hash == 0 && near(s, out[n-1].to, w.from) { // 1, 2, 3 is one gap
			n--
			w.from = out[n].from
		}
		out = append(out[:n], w)
	}
	for i := 0; i < len(s) && len(out)-start < most; {
		c := s[i]
		if c == '"' || c == '\'' {
			if from, to, ok := quoted(s, i); ok { // a name of one to three words is one word, so that "a b" and "c" can be the same
				if w, one := phrase(s[from:to]); one {
					add(from, to, w)
					i = to + 1
					continue
				}
			}
			i++
			continue
		}
		if separator[c] {
			i++
			continue
		}
		end := i
		if c == '/' || scheme(s[i:]) { // an address may have = and other signs
			for end < len(s) && !strings.ContainsRune(" \t\r\n\"'<>|", rune(s[end])) {
				end++
			}
			if j := strings.IndexByte(s[i:end], ')'); j > 0 && !strings.Contains(s[i:i+j], "(") {
				end = i + j
			}
		} else {
			for end < len(s) && !separator[s[end]] && (s[end] != '\'' || end+1 < len(s) && !separator[s[end+1]]) && s[end] != '"' {
				end++
			}
		}
		from, to := trim(s, i, end)
		if from < to {
			// "code:504" and "db-1:5432" are two words
			if j := strings.LastIndexByte(s[from:to], ':'); j > 0 && hasDigit(s[from+j+1:to]) && wordy(s[from:from+j]) && !hasDigit(s[from:from+j]) {
				add(from, from+j, word{hash: hashOf(s[from : from+j])})
				from += j + 1
			}
			add(from, to, classify(s, from, to, out[start:]))
		}
		i = max(end, i+1)
	}
	return out
}

var separator = func() (t [256]bool) {
	for _, c := range []byte(" \t\r\n,;=()[]{}<>|\"") {
		t[c] = true
	}
	return t
}()

// trim takes signs from both ends of a word.
func trim(s string, from, to int) (int, int) {
	for from < to && strings.IndexByte("'`.:!?*&~+-#%^\\", s[from]) >= 0 {
		from++
	}
	for from < to && strings.IndexByte("'`.:!?*&~+-#%^\\/", s[to-1]) >= 0 {
		if s[to-1] == '%' && to-2 >= from && digit(s[to-2]) {
			break
		}
		to--
	}
	return from, to
}

// near tells whether only signs stand between two places.
func near(s string, a, b int) bool {
	for i := a; i < b; i++ {
		if c := s[i]; c >= utf8.RuneSelf || digit(c) || letter(c) {
			return false
		}
	}
	return true
}

// quoted finds the end of a text in quotes that starts at i. An apostrophe inside a word is not a quote.
func quoted(s string, i int) (from, to int, ok bool) {
	q := s[i]
	if i > 0 && !separator[s[i-1]] && s[i-1] != ':' {
		return 0, 0, false
	}
	for j := i + 1; j < len(s) && j < i+300 && s[j] != '\n'; j++ {
		if s[j] == q && s[j-1] != '\\' && (j+1 == len(s) || separator[s[j+1]] || strings.IndexByte(".:!?'", s[j+1]) >= 0) {
			return i + 1, j, j > i+1
		}
	}
	return 0, 0, false
}

// phrase makes one word of a short text. A longer one is not a name but a message, its words count on their own.
func phrase(s string) (word, bool) {
	if strings.Count(s, " ") > 2 || request(s) {
		return word{}, false
	}
	var few [8]word
	l := split(s, few[:0], 8)
	switch {
	case len(l) == 0 || len(l) == 1 && l[0].hash == 0:
		return word{}, true
	case len(l) == 1 && l[0].text == "":
		return word{hash: hashOf(s), text: s}, true
	}
	t := join(s, l)
	return word{hash: hashOf(t), text: t}, true
}

// request: GET /pay HTTP/1.1
func request(s string) bool {
	m, rest, _ := strings.Cut(s, " ")
	return len(m) > 2 && len(m) < 8 && strings.HasPrefix(rest, "/") && strings.Trim(m, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == ""
}

// join writes a text with its gaps.
func join(s string, l []word) string {
	var b strings.Builder
	at := 0
	if len(l) > 0 {
		at = l[0].from
	}
	for i := range l {
		b.WriteString(s[at:l[i].from])
		b.WriteString(l[i].show(s))
		at = l[i].to
	}
	return b.String()
}

func digit(c byte) bool   { return c >= '0' && c <= '9' }
func letter(c byte) bool  { c |= 0x20; return c >= 'a' && c <= 'z' }
func capital(c byte) bool { return c >= 'A' && c <= 'Z' }

func hasDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if digit(s[i]) {
			return true
		}
	}
	return false
}

// wordy: letters and what joins them
func wordy(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(letter(c) || digit(c) || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return s != ""
}

func scheme(s string) bool {
	i := 0
	for i < len(s) && i < 12 && (letter(s[i]) || s[i] == '+' || s[i] == ':' || digit(s[i])) {
		i++
	}
	return i > 3 && i < len(s) && s[i-1] == ':' && strings.HasPrefix(s[i:], "//")
}

func calendar(s string) bool {
	if len(s) != 3 || !capital(s[0]) {
		return false
	}
	return strings.Contains("Jan Feb Mar Apr May Jun Jul Aug Sep Oct Nov Dec Mon Tue Wed Thu Fri Sat Sun", s)
}

// Words before a number that is not a quantity but a name: status 503 is another error than status 404.
var naming = map[string]bool{"status": true, "statuscode": true, "code": true, "errno": true, "error": true, "sqlstate": true, "http": true, "errorcode": true, "rc": true, "signal": true}

// Usual words with digits.
var known = map[string]bool{"utf8": true, "utf-8": true, "http2": true, "http/1.1": true, "http/1.0": true, "http/2.0": true, "x509": true, "md5": true, "sha1": true, "sha256": true, "ipv4": true, "ipv6": true,
	"base64": true, "oauth2": true, "log4j": true, "h2": true, "k8s": true, "x86_64": true, "s3": true, "p12": true, "pkcs12": true, "tls1.2": true, "tlsv1.2": true, "tls1.3": true, "tlsv1.3": true}

// classify looks at one word: is it the same every time?
func classify(s string, from, to int, before []word) word {
	w := s[from:to]
	if !hasDigit(w) {
		switch {
		case len(w) > maxLong:
			return word{}
		case strings.IndexByte(w, '@') > 0 && strings.IndexByte(w[strings.IndexByte(w, '@'):], '.') > 0: // an e-mail address
			return word{}
		case strings.IndexByte(w, '?') > 0 && strings.IndexByte(w, '/') >= 0:
			t := w[:strings.IndexByte(w, '?')]
			return word{hash: hashOf(t), text: t}
		}
		return word{hash: hashOf(w)}
	}
	if len(w) < 9 && known[strings.ToLower(w)] {
		return word{hash: hashOf(w)}
	}
	if strings.IndexByte(w, '/') >= 0 && !strings.HasPrefix(w, "+") {
		if t := address(w); t != gap {
			return word{hash: hashOf(t), text: t}
		}
		return word{}
	}
	if isNumber(w) {
		if to-from <= 5 && named(s, from, to, before) {
			return word{hash: hashOf(w)}
		}
		return word{}
	}
	if len(w) > maxLong {
		return word{}
	}
	if code(w) && (to < len(s) && (s[to] == ':' || s[to] == ']') || from == 0) || mnemonic(w) { // ORA-00942: ..., [MY-010068]
		return word{hash: hashOf(w)}
	}
	if i := strings.IndexByte(w, '@'); i > 0 { // ge.app.User@1a2b3c, but not nika1@example.ge
		if dotted(w[:i]) && strings.IndexByte(w[i:], '.') < 0 {
			return word{hash: hashOf(w[:i]), text: w[:i] + "@" + gap}
		}
		return word{}
	}
	if dotted(w) || camel(w) {
		return word{hash: hashOf(w)}
	}
	return word{}
}

func isNumber(w string) bool {
	for i := 0; i < len(w); i++ {
		if !digit(w[i]) {
			return false
		}
	}
	return true
}

// named: "status=503", "code: 1045", "(111: Connection refused)"
func named(s string, from, to int, before []word) bool {
	if from > 0 && s[from-1] == '(' && strings.HasPrefix(s[to:], ": ") {
		return true
	}
	if len(before) == 0 {
		return false
	}
	p := before[len(before)-1]
	return p.hash != 0 && p.to-p.from < 12 && from-p.to <= 2 && near(s, p.to, from) && naming[strings.ToLower(s[p.from:p.to])]
}

// mnemonic: LINEPROTO-3-UPDOWN and ASA-3-713194, the names of messages of Cisco
func mnemonic(w string) bool {
	severity := 0
	for i := 0; i < len(w); i++ {
		switch c := w[i]; {
		case digit(c) && i > 1 && i+4 < len(w) && w[i-1] == '-' && w[i+1] == '-':
			severity++
		case !capital(c) && !digit(c) && c != '_' && c != '-':
			return false
		}
	}
	return severity == 1 && capital(w[0]) && capital(w[1])
}

// code: ORA-00942, WFLYEJB0034, AH00124
func code(w string) bool {
	i := 0
	for i < len(w) && (capital(w[i]) || w[i] == '_') {
		i++
	}
	if i < 2 || i == len(w) {
		return false
	}
	if w[i] == '-' {
		i++
	}
	n := 0
	for i+n < len(w) && digit(w[i+n]) {
		n++
	}
	return n >= 2 && n <= 6 && len(w)-i-n <= 1
}

// dotted: the name of a class or a package, like org.h2.jdbc.JdbcSQLException. db1.local is not one.
func dotted(w string) bool {
	last, parts := 0, 1
	for i := 0; i < len(w); i++ {
		c := w[i]
		if c == '.' {
			if i == last || digit(w[last]) {
				return false
			}
			last = i + 1
			parts++
		} else if !(letter(c) || digit(c) || c == '_' || c == '$') {
			return false
		}
	}
	return parts >= 2 && last < len(w) && capital(w[last]) && len(w)-last > 2
}

// camel: Base64Util and OAuth2Controller are names, Xk29fjQ is not.
func camel(w string) bool {
	if len(w) < 6 || !capital(w[0]) {
		return false
	}
	runs, digits, small := 0, 0, 0
	for i := 0; i < len(w); i++ {
		switch c := w[i]; {
		case digit(c):
			digits++
			if !digit(w[i-1]) {
				runs++
			}
		case c >= 'a' && c <= 'z':
			small++
		case !capital(c):
			return false
		}
	}
	return runs == 1 && digits <= 3 && small >= 4 && !digit(w[len(w)-1])
}

// address writes a path or a URL without its ids and without what follows the question mark.
func address(w string) string {
	if i := strings.IndexAny(w, "?#"); i > 0 {
		w = w[:i]
	}
	var b strings.Builder
	real := false
	for n := 0; ; n++ {
		i := strings.IndexByte(w, '/')
		p := w
		if i >= 0 {
			p = w[:i]
		}
		switch {
		case !hasDigit(p) && len(p) <= 60 || version(p) || camel(p):
			b.WriteString(p)
			real = real || p != "" && p[len(p)-1] != ':'
		default:
			if j := strings.LastIndexByte(p, ':'); j > 0 && !hasDigit(p[:j]) { // host:8080
				b.WriteString(p[:j+1])
				real = true
			}
			b.WriteString(gap)
		}
		if i < 0 {
			break
		}
		b.WriteByte('/')
		w = w[i+1:]
	}
	if !real {
		return gap
	}
	return b.String()
}

func version(p string) bool { return len(p) <= 3 && len(p) > 1 && p[0] == 'v' && isNumber(p[1:]) }
