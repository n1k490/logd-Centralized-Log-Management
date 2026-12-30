package fault

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"logd/internal/event"
)

// sign is what an error is recognized by.
type sign struct {
	first  string // the first line without time, level and logger
	logger string
	words  []word // of the first line, and after them of the message of the exception
	n      int    // how many belong to the first line
	trace
	base uint64 // what never becomes a gap: application, logger, exceptions, place
}

// read looks at an event. It returns false for what is not an error by itself: Java programs that print a stack trace
// instead of logging it make a record of every line.
func (x *sign) read(e *event.Event) bool {
	s := body(e)
	first, rest := s, ""
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		first, rest = s[:i], s[i+1:]
	}
	first = strings.TrimSpace(first)
	for first == "" && rest != "" { // the text begins in one of the next lines
		first, rest, _ = strings.Cut(rest, "\n")
		first = strings.Trim(first, " \t\r*=-#")
	}
	if rest == "" && (strings.HasPrefix(first, "at ") && strings.IndexByte(first, '(') > 0 || strings.HasPrefix(first, "... ") && strings.HasSuffix(first, " more") || strings.HasPrefix(first, "Caused by: ")) {
		return false
	}
	x.logger, x.trace = e.Logger, trace{}
	switch {
	case first == "":
	case first[0] == '{':
		first, rest = x.object(first, rest)
	case strings.Contains(first, `] "`):
		if t, ok := access(first); ok {
			first = t
		}
	case strings.Contains(first, ", client: "): // nginx: the address, the request and more follow
		i := strings.Index(first, ", client: ")
		t := first[:i]
		if j := strings.Index(first[i:], ", server: "); j > 0 {
			t += ", " + cut(first[i+j+2:], ",")
		}
		first = t
	default:
		if t := structured(first); t != "" {
			first = t
		} else {
			first = pairs(first)
		}
	}
	if rest != "" {
		x.trace = readTrace(rest)
	}
	if x.class == "" {
		if exception(first, x.place != "") { // the line is only the exception
			x.class, x.text = first, ""
			if i := strings.Index(first, ": "); i > 0 {
				x.class, x.text = first[:i], first[i+2:]
			}
			first = ""
		} else if x.place != "" { // Exception in thread "main" java.lang.IllegalStateException: text
			for _, w := range strings.Fields(first) {
				if w = strings.TrimRight(w, ":"); strings.IndexByte(w, '.') > 0 && exception(w, false) {
					x.class = w
				}
			}
		}
	}
	x.first = first
	x.words = split(first, x.words[:0], maxFirst)
	x.n = len(x.words)
	if x.text != "" {
		x.words = split(x.text, x.words, maxWords-x.n)
	}
	h := mix(hashOf(e.App), hashOf(x.logger))
	if x.class != "" || x.place != "" {
		h = mix(mix(mix(h, hashOf(x.class)), x.outer), steady(x.place))
	}
	x.base = mix(mix(h, uint64(x.n)), uint64(len(x.words)))
	return true
}

// id is the number of the error.
func (x *sign) id() uint64 { return number(x.base, x.words) }

func number(base uint64, l []word) uint64 {
	h := base
	for i := range l {
		h = mix(h, l[i].hash)
	}
	h ^= h >> 33 // the last bits must depend on everything
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return max(h, 1)
}

func mix(h, x uint64) uint64 { return (h ^ x ^ h>>29) * 0x9fb21c651e98df25 }

// body is the text after time, level, thread and logger.
func body(e *event.Event) string {
	if e.Head > 0 {
		return e.Msg[e.Head:]
	}
	i := 0
	for n := int(e.Body); n > 0 && i < len(e.Msg); n-- {
		_, w := utf8.DecodeRuneInString(e.Msg[i:])
		i += w
	}
	return e.Msg[i:]
}

// access writes a line of a web server as "HTTP 502 POST /api/pay/…"
func access(s string) (string, bool) {
	i := strings.Index(s, `] "`)
	r := s[i+3:]
	j := strings.Index(r, `" `)
	if j < 0 || len(r) < j+5 || !isNumber(r[j+2:j+5]) {
		return "", false
	}
	request, status := r[:j], r[j+2:j+5]
	if f := strings.Fields(request); len(f) >= 2 {
		request = f[0] + " " + f[1]
	}
	return "HTTP " + status + " " + request, true
}

// object reads one JSON object: the message, the error and the stack trace.
func (x *sign) object(s, rest string) (first, more string) {
	var o map[string]any
	if json.Unmarshal([]byte(s), &o) != nil {
		return s, rest
	}
	find := func(names ...string) string {
		for _, n := range names {
			switch v := o[n].(type) {
			case string:
				if v != "" {
					return v
				}
			case map[string]any: // "error": {"message": "..."}
				for _, k := range []string{"message", "msg", "name", "type"} {
					if t, ok := v[k].(string); ok && t != "" {
						return t
					}
				}
			}
		}
		return ""
	}
	first = find("msg", "message", "@message", "log", "text", "event", "MESSAGE")
	if e := find("error", "err", "exception", "error.message", "reason", "cause"); e != "" && e != first {
		if first != "" {
			first += ": "
		}
		first += e
	}
	if first == "" {
		return s, rest
	}
	if x.logger == "" {
		x.logger = find("logger", "logger_name", "component", "module", "name")
	}
	first, more, _ = strings.Cut(first, "\n")
	if t := find("stack_trace", "stack", "stacktrace", "exception.stacktrace", "error.stack_trace"); t != "" {
		more = t
	}
	return first, more
}

// structured shortens what a device writes instead of a text: RT_SCREEN_TCP [junos@2636.1.1.1.2.39 attack-name="SYN flood!" source-address="1.2.3.4" ...].
// Check Point writes [action:"Drop"; src:"1.2.3.4"; ...]. It returns "" for every other line.
func structured(s string) string {
	i := strings.IndexByte(s, '[')
	if i < 0 || i > 0 && strings.IndexByte(s, ' ') != i-1 {
		return ""
	}
	out := strings.TrimRight(s[:i], " ")
	for s, i = s[i+1:], 0; ; i++ {
		q := strings.IndexByte(s, '"')
		if q < 2 || s[q-1] != '=' && s[q-1] != ':' || strings.IndexByte(s[:q], ']') >= 0 {
			if i == 0 {
				return ""
			}
			return out
		}
		key, end := s[:q-1], q+1
		if k := strings.LastIndexAny(key, " ;["); k >= 0 {
			key = key[k+1:]
		}
		for end < len(s) && s[end] != '"' {
			if s[end] == '\\' {
				end++
			}
			end++
		}
		switch key {
		case "action", "attack", "attack-name", "protection_name", "reason", "error-message", "message", "msg", "event", "EventID", "log_sys_message":
			if v := s[q+1 : min(end, len(s))]; v != "" && out != "" {
				out += ", " + v
			} else {
				out += v
			}
		}
		s = s[min(end+1, len(s)):]
	}
}

// pairs shortens a line of key=value to what says what has happened. Every other line stays as it is.
func pairs(s string) string {
	if n := strings.IndexByte(s, '='); n < 1 || !wordy(s[:n]) || strings.Count(s, "=") < 4 {
		return s
	}
	var out []string
	for i := 0; i < len(s); {
		j := strings.IndexByte(s[i:], '=')
		if j < 0 {
			break
		}
		key := s[i : i+j]
		if k := strings.LastIndexAny(key, " ,|"); k >= 0 {
			key = key[k+1:]
		}
		i += j + 1
		var v string
		if i < len(s) && s[i] == '"' {
			end := i + 1
			for end < len(s) && s[end] != '"' {
				if s[end] == '\\' {
					end++
				}
				end++
			}
			v = s[i+1 : min(end, len(s))]
			i = min(end+1, len(s))
		} else {
			end := strings.IndexAny(s[i:], " ,|")
			if end < 0 {
				end = len(s) - i
			}
			v = s[i : i+end]
			i += end
		}
		switch strings.ToLower(key) {
		case "msg", "message", "err", "error", "reason", "logdesc", "component", "module", "type", "subtype", "action", "attack", "event":
			if v != "" {
				out = append(out, v)
			}
		}
	}
	if len(out) == 0 {
		return s
	}
	return strings.Join(out, ", ")
}
