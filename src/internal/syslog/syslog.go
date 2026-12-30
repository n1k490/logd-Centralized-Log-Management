// Package syslog splits a TCP stream into messages and reads the syslog header (RFC 5424, RFC 3164 and what devices really send).
package syslog

import (
	"bytes"
	"io"
	"strings"
	"time"

	"logd/internal/event"
)

// Header is what the syslog envelope says. All slices point into the message.
type Header struct {
	Facility, Severity uint8
	Time               int64 // unix ms, 0 if missing or without a time zone
	Hostname           []byte
	App                []byte
	ID                 []byte // what kind of message it is, like RT_FLOW_SESSION_DENY
	Data               []byte // [name key="value" ...] in one line; Juniper and Check Point write everything there and no text at all
}

const defaultPri = 13 // user.notice, as the RFC says for messages without a priority

// Parse reads the header and returns the text after it. It never fails: what it does not know becomes text.
func Parse(m []byte) (h Header, text []byte) {
	h.Facility, h.Severity = defaultPri/8, defaultPri%8
	if len(m) > 2 && m[0] == '<' {
		p, i := 0, 1
		for ; i < len(m) && i < 5 && m[i] >= '0' && m[i] <= '9'; i++ {
			p = p*10 + int(m[i]-'0')
		}
		if i > 1 && i < len(m) && m[i] == '>' && p <= 191 {
			h.Facility, h.Severity = uint8(p/8), uint8(p%8)
			m = m[i+1:]
			if len(m) > 2 && m[0] == '1' && m[1] == ' ' {
				if t, ok := parse5424(m[2:], &h); ok {
					return h, t
				}
			}
		}
	}
	return h, parse3164(m, &h)
}

// 5424: TIMESTAMP HOSTNAME APP-NAME PROCID MSGID STRUCTURED-DATA [MSG]
func parse5424(m []byte, h *Header) ([]byte, bool) {
	var f [5][]byte
	var rest []byte // after the name of the application
	for i := range f {
		if i == 3 {
			rest = m
		}
		j := bytes.IndexByte(m, ' ')
		if i == 0 && j == 10 && len(m) > 19 && m[13] == ':' { // older versions of Check Point: 2018-03-21 17:25:25
			j = 11 + bytes.IndexByte(m[11:], ' ')
		}
		if j < 0 || i == 0 && j == 10 {
			return nil, false
		}
		f[i], m = m[:j], m[j+1:]
	}
	if len(f[0]) != 1 || f[0][0] != '-' {
		ms, ok := stamp(f[0])
		if !ok {
			return nil, false
		}
		h.Time = ms
	}
	h.Hostname, h.App = nilDash(f[1]), nilDash(f[2])
	// structured data: "-" or [id name="value" ...][...]
	switch {
	case len(m) > 0 && m[0] == '-' && (len(m) == 1 || m[1] == ' '):
		h.ID, m = nilDash(f[4]), m[1:]
	case len(m) > 0 && m[0] == '[':
		h.ID = nilDash(f[4])
		h.Data, m = data(m)
	case len(m) > 0: // some programs leave fields out, then the words after the name already are the text
		m = rest
	default:
		h.ID = nilDash(f[4])
	}
	if len(m) > 0 && m[0] == ' ' {
		m = m[1:]
	}
	return bytes.TrimPrefix(m, []byte("\xef\xbb\xbf")), true
}

// stamp reads the time. Juniper and older versions of Check Point do not say of which time zone it is; then it is a time, but it tells nothing.
func stamp(b []byte) (ms int64, ok bool) {
	s := string(b)
	if len(s) > 10 && s[10] == ' ' {
		s = s[:10] + "T" + s[11:]
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixMilli(), true
	}
	_, err := time.Parse("2006-01-02T15:04:05", s)
	return 0, err == nil
}

// data cuts the structured data from the text after it. What only describes the way of the message is left out.
func data(m []byte) (d, rest []byte) {
	all := m
	whole := true
	for len(m) > 0 && m[0] == '[' {
		i, quoted := 1, false
		for ; i < len(m); i++ {
			if quoted && m[i] == '\\' {
				i++
			} else if m[i] == '"' {
				quoted = !quoted
			} else if m[i] == ']' && !quoted && (i+1 == len(m) || m[i+1] == ' ' || m[i+1] == '[') {
				break
			}
		}
		if i >= len(m) { // it has no end, so this is text
			break
		}
		if part := m[:i+1]; noise(part) {
			whole = false
		} else if whole {
			d = all[:len(all)-len(m)+i+1]
		} else {
			d = append(append([]byte{}, d...), part...)
		}
		m = m[i+1:]
	}
	return oneLine(d), m
}

var way = [][]byte{[]byte("[timeQuality"), []byte("[origin"), []byte("[meta")} // the three names that the RFC defines

func noise(part []byte) bool {
	for _, w := range way {
		if bytes.HasPrefix(part, w) && len(part) > len(w) && (part[len(w)] == ' ' || part[len(w)] == ']') {
			return true
		}
	}
	return false
}

// oneLine replaces line ends and the spaces around them. Windows has them in some values.
func oneLine(b []byte) []byte {
	if bytes.IndexByte(b, '\n') < 0 && bytes.IndexByte(b, '\r') < 0 {
		return b
	}
	return bytes.Join(bytes.Fields(b), []byte(" "))
}

// Param returns the value of a field in the structured data, like EventID.
func Param(d []byte, name string) []byte {
	i := bytes.Index(d, []byte(" "+name+`="`))
	if i < 0 {
		return nil
	}
	v := d[i+len(name)+3:]
	if j := bytes.IndexByte(v, '"'); j >= 0 {
		return v[:j]
	}
	return nil
}

func nilDash(b []byte) []byte {
	if len(b) == 1 && b[0] == '-' {
		return nil
	}
	return b
}

const months = "JanFebMarAprMayJunJulAugSepOctNovDec"

// 3164: "Dec 28 21:50:01 host tag[pid]: text", with many variations
func parse3164(m []byte, h *Header) []byte {
	rest := m
	if len(rest) >= 16 && rest[3] == ' ' && rest[6] == ' ' && rest[9] == ':' && rest[12] == ':' && rest[15] == ' ' && strings.Contains(months, string(rest[:3])) {
		rest = rest[16:]
		if len(rest) > 5 && rest[4] == ' ' && rest[0] == '2' && rest[1] == '0' && number(rest[2:4]) { // HPE and Aruba write the year after the time
			rest = rest[5:]
		}
	} else if i := bytes.IndexByte(rest, ' '); i >= 19 && i <= 35 && rest[4] == '-' && rest[10] == 'T' { // rsyslog with a long date
		t, err := time.Parse(time.RFC3339Nano, string(rest[:i]))
		if err != nil {
			return m
		}
		h.Time = t.UnixMilli()
		rest = rest[i+1:]
	} else {
		// no date: "tag: text" is still useful, anything else is text
		if app, t, ok := tag(rest); ok && len(app) <= 32 && bytes.IndexByte(app, '.') < 0 {
			if _, level := event.ParseLevel(string(app)); !level { // "ERROR: text" is no program
				h.App = app
				return t
			}
		}
		return m
	}
	// the host name is missing if the next word already is the tag
	if app, t, ok := tag(rest); ok {
		h.App = app
		return t
	}
	if i := bytes.IndexByte(rest, ' '); i > 0 {
		h.Hostname = rest[:i]
		rest = rest[i+1:]
		if app, t, ok := tag(rest); ok {
			h.App = app
			return t
		}
	}
	return rest
}

func number(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// tag reads "name:", "name[pid]:" at the start of b.
func tag(b []byte) (app, text []byte, ok bool) {
	i := 0
	for i < len(b) && i <= 64 && nameByte(b[i]) {
		i++
	}
	if i == 0 || i > 64 || i >= len(b) || b[0] >= '0' && b[0] <= '9' {
		return nil, nil, false
	}
	app = b[:i]
	if b[i] == '[' {
		j := bytes.IndexByte(b[i:], ']')
		if j < 0 || j > 24 {
			return nil, nil, false
		}
		i += j + 1
	}
	if i >= len(b) || b[i] != ':' {
		return nil, nil, false
	}
	i++
	if i < len(b) && b[i] != ' ' { // "10:15:20" or "a:b" is not a tag
		return nil, nil, false
	}
	if i < len(b) {
		i++
	}
	return app, b[i:], true
}

func nameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' || c == '/' || c == '(' || c == ')'
}

// Reader cuts a TCP stream into messages. It accepts one message per line and the "length message" form (RFC 6587), also mixed.
type Reader struct {
	r        io.Reader
	buf      []byte
	from, to int
	max      int
	skip     bool // the rest of a message that was too long
	Cut      int  // messages that were shortened
}

func NewReader(r io.Reader, max int) *Reader {
	return &Reader{r: r, buf: make([]byte, 64<<10), max: max}
}

// Buffered tells whether Next can return without waiting for the network.
func (r *Reader) Buffered() bool {
	return r.from < r.to && bytes.IndexByte(r.buf[r.from:r.to], '\n') >= 0
}

// Next returns the next message. The slice is valid until the following call.
func (r *Reader) Next() ([]byte, error) {
	for {
		if m, ok := r.take(); ok {
			return m, nil
		}
		if err := r.fill(); err != nil {
			if err == io.EOF && r.from < r.to && !r.skip { // the last line had no line end
				m := r.buf[r.from:r.to]
				r.from = r.to
				return bytes.TrimRight(m, "\r\n"), nil
			}
			return nil, err
		}
	}
}

func (r *Reader) take() ([]byte, bool) {
	for {
		b := r.buf[r.from:r.to]
		if len(b) == 0 {
			return nil, false
		}
		if r.skip {
			i := bytes.IndexByte(b, '\n')
			if i < 0 {
				r.from = r.to
				return nil, false
			}
			r.from += i + 1
			r.skip = false
			continue
		}
		if b[0] >= '1' && b[0] <= '9' { // "123 <13>..."
			n, i := 0, 0
			for i < len(b) && i < 8 && b[i] >= '0' && b[i] <= '9' {
				n = n*10 + int(b[i]-'0')
				i++
			}
			if i == len(b) && i < 8 {
				return nil, false // the number may go on
			}
			if i+1 == len(b) && b[i] == ' ' {
				return nil, false
			}
			if i+1 < len(b) && b[i] == ' ' && b[i+1] == '<' && n <= r.max {
				if len(b) < i+1+n {
					return nil, false
				}
				m := b[i+1 : i+1+n]
				r.from += i + 1 + n
				return bytes.TrimRight(m, "\r\n"), true
			}
		}
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if len(b) >= r.max {
				r.from, r.skip = r.to, true
				r.Cut++
				return b[:r.max], true
			}
			return nil, false
		}
		r.from += i + 1
		m := bytes.TrimRight(b[:i], "\r")
		if len(m) == 0 {
			continue
		}
		return m, true
	}
}

func (r *Reader) fill() error {
	if r.from > 0 {
		r.to = copy(r.buf, r.buf[r.from:r.to])
		r.from = 0
	}
	if r.to == len(r.buf) { // take gives up at r.max, so this stays small
		r.buf = append(r.buf, make([]byte, len(r.buf))...)
	}
	n, err := r.r.Read(r.buf[r.to:])
	r.to += n
	if n > 0 {
		return nil
	}
	return err
}
