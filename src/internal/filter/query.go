package filter

import (
	"net/url"
	"strconv"
	"strings"

	"logd/internal/say"
)

// Read understands the parameters in the address of the page:
// src=host|application, src=host or src=@group (repeated), lv=234, q=text, re=1, x=text, fac=21, g=number of an error in hex
func Read(q url.Values) (f Filter, err error) {
	f.Sources, f.Hosts, f.Groups = map[[2]string]bool{}, map[string]bool{}, map[int]bool{}
	for _, s := range q["src"] {
		if host, app, ok := strings.Cut(s, "|"); ok {
			f.Sources[[2]string{host, app}] = true
		} else if no, ok := strings.CutPrefix(s, "@"); ok {
			n, e := strconv.Atoi(no)
			if e != nil || n < 0 {
				n = -1 // no server is in there
			}
			f.Groups[n] = true
		} else if s != "" {
			f.Hosts[s] = true
		}
	}
	for _, c := range q.Get("lv") {
		if c >= '0' && c <= '5' {
			f.Levels |= 1 << (c - '0')
		}
	}
	if f.Levels == 63 {
		f.Levels = 0
	}
	if n, e := strconv.Atoi(q.Get("fac")); e == nil && n >= 0 && n <= 23 {
		f.Facility = n + 1
	}
	if n, e := strconv.ParseUint(q.Get("g"), 16, 64); e == nil && n != 0 {
		f.Faults = map[uint64]bool{n: true}
	}
	f.Text, f.Regex, f.Not = q.Get("q"), q.Get("re") == "1", q.Get("x")
	if len(f.Text) > 2000 || len(f.Not) > 2000 {
		return f, say.T("The text is too long")
	}
	return f, f.Prepare()
}
