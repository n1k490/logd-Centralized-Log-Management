// Package filter decides which events somebody wants to see. The live page asks it in memory,
// and package store turns the same filter into a condition for the database.
package filter

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"logd/internal/event"
)

// Filter is what the filter bar says. The zero value shows everything.
type Filter struct {
	Sources  map[[2]string]bool    // host, application
	Hosts    map[string]bool       // whole servers
	Groups   map[int]bool          // whole groups of servers, 0 is for all that have none. Without Sources, Hosts and Groups: everything
	Grouped  func() map[string]int // server: its group, needed for Groups
	Host     string                // only this server; empty: all
	Levels   uint8                 // one bit for every level; 0: all
	Facility int                   // facility + 1; 0: all
	Faults   map[uint64]bool       // only these errors, see package fault; empty: all
	Text     string                // what must be in the line, see Parse
	Regex    bool                  // Text is a regular expression
	Not      string                // what must not be in the line

	// Prepare fills these
	Want, Unwanted [][]Term   // the line needs all terms of at least one list
	Pattern        string     // the regular expression without regard to the case
	Whole          bool       // the expression counts for the whole line, also for the time at its start
	Needs          [][]string // the expression cannot match without one text of every list; lower case

	re    *regexp.Regexp
	quick [][]string // like Needs, for every line in memory: looking for texts first is much faster than the expression
}

// Term is a piece of text that a line must contain. The case of Latin letters does not matter.
//
// It may stand inside a longer word: "payment" is also in PaymentService. But numbers and ids count only as a whole,
// because a search for 404 should not find 14042 and 3f404a1c. See IDs.
type Term struct {
	Text string // in lower case
	Word bool   // whole words only
	Any  bool   // also inside numbers and ids
	Time bool   // looks like a time, so the time at the start of the line counts too

	// For a text of several words, like id=404, this decides: what must not stand right before it and right after it.
	Before, After Side
	single        bool // one word, so it is looked up in the index
}

// Side is a condition for what stands next to a text.
type Side uint8

const (
	Free     Side = iota
	NoDigit       // the text has a digit there, and the number must be complete
	Complete      // the text has a number or an id there. It may only go on if that makes it a usual word: 15 is found in 15ms, but not in 150ms and 15ab
)

// The same conditions as regular expressions. x counts like the letters of ids because of 0x7f3a.
const (
	alnum = `0-9A-Za-z`
	plain = `[g-wyzG-WYZ]` // no id has these letters
)

// Before returns the expression for the left side of a text, or nothing.
func (x Side) Before() string {
	return [...]string{"", `(?:^|[^0-9])`, `(?:^|[^` + alnum + `]|` + plain + `(?:[` + alnum + `]*[A-Za-z])?)`}[x]
}

// After returns the expression for the right side of a text, or nothing.
func (x Side) After() string {
	return [...]string{"", `(?:$|[^0-9])`, `(?:$|[^` + alnum + `]|` + plain + `|[a-fxA-FX][0-9a-fxA-FX]*` + plain + `)`}[x]
}

// before tells whether a text may begin at position i of s.
func (x Side) before(s string, i int) bool {
	if i == 0 || x == Free || !Latin(s[i-1]) {
		return true
	}
	if digit(s[i-1]) || x == NoDigit {
		return !digit(s[i-1])
	}
	for from := max(0, i-longest); i > from && Latin(s[i-1]); i-- {
		if usual(s[i-1]) {
			return true
		}
	}
	return false
}

// after tells whether a text may end before position i of s.
func (x Side) after(s string, i int) bool {
	if i == len(s) || x == Free || !Latin(s[i]) {
		return true
	}
	if digit(s[i]) || x == NoDigit {
		return !digit(s[i])
	}
	for to := min(len(s), i+longest); i < to && Latin(s[i]); i++ {
		if usual(s[i]) {
			return true
		}
	}
	return false
}

// usual tells whether c is a letter that no id has.
func usual(c byte) bool { c |= 0x20; return c >= 'g' && c <= 'z' && c != 'x' }

// sides finds the conditions for a text that is not in quotes.
func sides(s string) (before, after Side) {
	side := func(word string, end byte) Side {
		switch {
		case IsID(word):
			return Complete
		case digit(end):
			return NoDigit
		}
		return Free
	}
	n := strings.IndexFunc(s, func(r rune) bool { return r >= utf8.RuneSelf || !Latin(byte(r)) })
	if n < 0 {
		n = len(s)
	}
	from, _ := run(s, len(s))
	return side(s[:n], s[0]), side(s[from:], s[len(s)-1])
}

// IDs is what counts as a number or an id in a text of small letters: 404, 8b9b1d64, 0x7f3a, and long numbers also inside
// other words, like in order1234567. The word index of the database uses the same expression; for it _ is a space.
const IDs = `\b(?:0x)?[0-9a-f]*[0-9][0-9a-f]*\b|[0-9]{6,}`

const longNumber = 6 // digits

var longNumbers = regexp.MustCompile(`[0-9]{6}`)

// The time at the start of a line is not a part of its text: a search for 404 should not find the lines of 21:50:12,404.
// Only what looks like a time itself is also looked for there.
var timeLike = regexp.MustCompile(`\d\d:\d|\d{4}-\d`)

// Parse reads what people type: words that must all be there in any order, "exactly this" in quotes, and | between alternatives.
// A star at the start or at the end of a word, like 7203*, also finds parts of numbers and ids.
func Parse(s string) (out [][]Term) {
	var all []Term
	end := func() {
		if len(all) > 0 {
			out = append(out, all)
			all = nil
		}
	}
	add := func(text string, word bool) {
		t := Term{Text: Lower(text), Word: word}
		if x := strings.Trim(t.Text, "*"); !word && x != "" && x != t.Text {
			t.Text, t.Any = x, true
		}
		t.Time = timeLike.MatchString(t.Text)
		if !t.Word && !t.Any {
			from, _ := run(t.Text, len(t.Text))
			t.single = from == 0 && len(t.Text) < longest && (IsID(t.Text) || !longNumbers.MatchString(t.Text))
			t.Before, t.After = sides(t.Text)
		}
		all = append(all, t)
	}
	for i := 0; i < len(s); {
		r, w := utf8.DecodeRuneInString(s[i:])
		switch {
		case unicode.IsSpace(r):
			i += w
			continue
		case r == '|':
			end()
			i++
			continue
		case r == '"':
			if n := closing(s[i+1:]); n >= 0 {
				add(strings.TrimSpace(s[i+1:i+1+n]), true)
				i += n + 2
				continue
			}
		}
		n := strings.IndexFunc(s[i:], func(r rune) bool { return r == '|' || unicode.IsSpace(r) })
		if n < 0 {
			n = len(s) - i
		}
		add(s[i:i+n], false)
		i += n
	}
	end()
	return out
}

// closing finds the quote that ends a quoted text. It stands before a space, so "status":500 is not a quoted text but a piece of JSON.
func closing(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] != '"' || strings.TrimSpace(s[:i]) == "" {
			continue
		}
		if r, _ := utf8.DecodeRuneInString(s[i+1:]); i+1 == len(s) || r == '|' || unicode.IsSpace(r) {
			return i
		}
	}
	return -1
}

// Prepare must be called once before Match.
func (f *Filter) Prepare() error {
	if f.Regex && f.Text != "" {
		f.Pattern = "(?i)" + f.Text
		re, err := regexp.Compile(f.Pattern)
		if err != nil {
			if _, own := regexp.Compile(f.Text); own != nil { // the message without our prefix
				err = own
			}
			return fmt.Errorf("%s", strings.TrimPrefix(err.Error(), "error parsing regexp: "))
		}
		f.re = re
		tree, err := syntax.Parse(f.Pattern, syntax.Perl)
		if err != nil {
			return err
		}
		f.quick = needs(tree)
		if f.Whole = timeLike.MatchString(f.Text) || anchored(tree); !f.Whole {
			f.Needs = slices.Clone(f.quick)
		}
		slices.SortStableFunc(f.quick, func(a, b []string) int { return shortest(b) - shortest(a) }) // the rarest first
	} else {
		f.Want = Parse(f.Text)
	}
	f.Unwanted = Parse(f.Not)
	return nil
}

// Source tells whether logs of this application are wanted.
func (f *Filter) Source(host, app string) bool {
	if f.Host != "" && f.Host != host {
		return false
	}
	if len(f.Sources)+len(f.Hosts)+len(f.Groups) == 0 {
		return true
	}
	return f.Sources[[2]string{host, app}] || f.Hosts[host] || len(f.Groups) > 0 && f.Groups[f.Members()[host]]
}

// Members returns the servers that have a group.
func (f *Filter) Members() map[string]int {
	if f.Grouped == nil {
		return nil
	}
	return f.Grouped()
}

func (f *Filter) Match(e *event.Event) bool {
	if f.Levels != 0 && f.Levels&(1<<e.Level) == 0 || f.Facility != 0 && f.Facility-1 != int(e.Facility) || !f.Source(e.Host, e.App) || len(f.Faults) > 0 && !f.Faults[e.Fault] {
		return false
	}
	if f.re != nil {
		s := e.Msg
		if !f.Whole {
			s = s[e.Clock:]
		}
		if !f.regex(s) {
			return false
		}
	} else if len(f.Want) > 0 && !matches(e, f.Want) {
		return false
	}
	return len(f.Unwanted) == 0 || !matches(e, f.Unwanted)
}

func (f *Filter) regex(s string) bool {
	for _, list := range f.quick {
		if !slices.ContainsFunc(list, func(w string) bool { return index(s, w) >= 0 }) {
			return false
		}
	}
	return f.re.MatchString(s)
}

// Fits tells whether a single text has what the filter looks for. Servers, levels and everything else do not matter.
func (f *Filter) Fits(s string) bool {
	e := event.Event{Msg: s}
	if f.re != nil {
		return f.regex(s)
	}
	return (len(f.Want) == 0 || matches(&e, f.Want)) && (len(f.Unwanted) == 0 || !matches(&e, f.Unwanted))
}

func matches(e *event.Event, any [][]Term) bool {
next:
	for _, all := range any {
		for _, t := range all {
			if !t.in(e) {
				continue next
			}
		}
		return true
	}
	return false
}

func (t Term) in(e *event.Event) bool {
	s := e.Msg
	if !t.Time {
		s = s[e.Clock:]
	}
	for from := 0; ; {
		i := index(s[from:], t.Text)
		if i < 0 {
			return false
		}
		i += from
		if t.fits(s, i, i+len(t.Text)) {
			return true
		}
		from = i + 1
	}
}

// fits tells whether the text that was found at i..j counts.
func (t Term) fits(s string, i, j int) bool {
	switch {
	case t.Any:
		return true
	case t.Word && IsID(t.Text):
		return alone(s, i, j)
	case t.Word:
		return (i == 0 || !Letter(s[i-1]) || !Letter(s[i])) && (j == len(s) || !Letter(s[j]) || !Letter(s[j-1]))
	case !t.single:
		return t.Before.before(s, i) && t.After.after(s, j)
	}
	return (i == 0 || !insideID(s, i)) && (j == len(s) || !insideID(s, j))
}

// alone tells whether a number or an id is complete at i..j.
func alone(s string, i, j int) bool {
	left, right := i > 0 && Latin(s[i-1]), j < len(s) && Latin(s[j])
	if !left && !right {
		return true
	}
	if j-i < longNumber || strings.ContainsFunc(s[i:j], func(r rune) bool { return r < '0' || r > '9' }) || left && digit(s[i-1]) || right && digit(s[j]) {
		return false
	}
	from, to := run(s, i)
	return !IsID(s[from:to]) // a long number inside another word
}

// Letter tells whether c belongs to a word, by the rule of the database: Latin letters, digits and everything that is not ASCII.
func Letter(c byte) bool { return Latin(c) || c >= utf8.RuneSelf }

// Latin tells whether c is a Latin letter or a digit.
func Latin(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

// insideID tells whether a number or an id goes over the border before position p.
func insideID(s string, p int) bool {
	if !Latin(s[p-1]) || !Latin(s[p]) {
		return false
	}
	from, to := run(s, p)
	return IsID(s[from:to]) || digit(s[p-1]) && digit(s[p]) && long(s, p)
}

const longest = 256 // a word that is longer than this is judged by its middle

// run returns the Latin letters and digits around p.
func run(s string, p int) (from, to int) {
	from, to = p, p
	for from > 0 && p-from < longest && Latin(s[from-1]) {
		from--
	}
	for to < len(s) && to-p < longest && Latin(s[to]) {
		to++
	}
	return from, to
}

// long tells whether the digits around position p are a long number.
func long(s string, p int) bool {
	if !digit(s[p]) {
		return false
	}
	n := 1
	for i := p - 1; i >= 0 && n < longNumber && digit(s[i]); i-- {
		n++
	}
	for i := p + 1; i < len(s) && n < longNumber && digit(s[i]); i++ {
		n++
	}
	return n >= longNumber
}

// IsID tells whether a word of Latin letters and digits is a number or an id.
func IsID(w string) bool {
	if len(w) > 2 && w[0] == '0' && (w[1] == 'x' || w[1] == 'X') {
		w = w[2:]
	}
	digits := false
	for i := range len(w) {
		switch c := w[i]; {
		case digit(c):
			digits = true
		case c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return digits
}

// Lower changes only Latin letters, like the word index does.
func Lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// index finds w, which must be in lower case, and ignores the case of Latin letters in s.
func index(s, w string) int {
	n := len(w)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	lo := w[0]
	up := lo
	if lo >= 'a' && lo <= 'z' {
		up = lo - 32
	}
	end := len(s) - n + 1 // the first letter must be before this
	next := func(c byte, i int) int {
		if j := strings.IndexByte(s[i:end], c); j >= 0 {
			return i + j
		}
		return end
	}
	atLo, atUp := next(lo, 0), end
	if up != lo {
		atUp = next(up, 0)
	}
	for {
		i := min(atLo, atUp)
		if i >= end {
			return -1
		}
		k := 1
		for k < n {
			c := s[i+k]
			if c >= 'A' && c <= 'Z' {
				c += 32
			}
			if c != w[k] {
				break
			}
			k++
		}
		if k == n {
			return i
		}
		if atLo == i {
			atLo = next(lo, i+1)
		} else {
			atUp = next(up, i+1)
		}
	}
}
