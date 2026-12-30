package store

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"logd/internal/event"
	"logd/internal/filter"
)

// This file turns a filter into SQL. The result must be the same as filter.Match gives in memory.
//
// In the fast table the two word indexes can answer most questions alone, without reading the text. For a longer text they
// leave only few records to compare. In the archive the indexes only tell which pieces of 8192 records can be left out,
// so there the text is always compared too.

const maxHints = 4 // more words would not leave out much more

// values are the parameters of a statement. All texts travel as parameters, never inside the statement.
type values map[string]string

func (p values) text(v string) string { return p.named("p", "String", v) }

// list is a list of texts as one value. ClickHouse takes at most 1000 parameters with 128 KB each.
func (p values) list(l []string) string {
	out := make([]string, len(l))
	for i, s := range l {
		out[i] = quote(s)
	}
	return p.array("Array(String)", out)
}

// pairs is the same for pairs.
func (p values) pairs(l [][2]string) string {
	out := make([]string, len(l))
	for i, x := range l {
		out[i] = "(" + quote(x[0]) + "," + quote(x[1]) + ")"
	}
	return p.array("Array(Tuple(String, String))", out)
}

const paramSize = 90000 // bytes in the address

func (p values) array(kind string, l []string) string {
	var out []string
	from, size := 0, 0
	for i := range l {
		n := len(url.QueryEscape(l[i])) + 3
		if size += n; size > paramSize && i > from {
			out = append(out, p.named(listName, kind, "["+strings.Join(l[from:i], ",")+"]"))
			from, size = i, n
		}
	}
	out = append(out, p.named(listName, kind, "["+strings.Join(l[from:], ",")+"]"))
	if len(out) == 1 {
		return out[0]
	}
	return "arrayConcat(" + strings.Join(out, ", ") + ")"
}

var quoter = strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\t", `\t`, "\r", `\r`, "\x00", `\0`)

func quote(s string) string { return "'" + quoter.Replace(s) + "'" }

const listName = "list"

func (p values) named(name, kind, v string) string {
	name += strconv.Itoa(len(p))
	p[name] = v
	return "{" + name + ":" + kind + "}"
}

type cond struct {
	par     values
	archive bool                                     // the indexes only tell which pieces can be left out, or there are none yet
	words   func(part string) (l []string, few bool) // all words with this part. Needed where the index cannot search for a part itself: in other alphabets and after NOT
	not     bool                                     // the condition is for logs that are not wanted
	reads   *bool                                    // becomes true if the text itself has to be read
	texts   int                                      // how many texts the filter has
}

func (c cond) read() {
	if c.reads != nil {
		*c.reads = true
	}
}

// where returns the condition as " AND ...", or nothing if the filter lets everything through.
func (c cond) where(f *filter.Filter) string {
	for _, l := range slices.Concat(f.Want, f.Unwanted) {
		c.texts += len(l)
	}
	out := c.simple(f)
	if f.Pattern != "" {
		out = append(out, c.pattern(f)...)
	} else if len(f.Want) > 0 {
		out = append(out, c.any(f.Want))
	}
	if len(f.Unwanted) > 0 {
		c.not = true
		out = append(out, "NOT "+c.any(f.Unwanted))
	}
	return join(out)
}

// numbersFor finds the table of numbers that can count what a filter lets through. If the filter looks at the text, there is none.
func numbersFor(f *filter.Filter) (x numbers, ok bool) {
	if f.Pattern != "" || len(f.Want) > 0 || len(f.Unwanted) > 0 {
		return x, false
	}
	if len(f.Faults) > 0 {
		return faults, f.Facility == 0
	}
	return counts, true
}

func join(l []string) string {
	if len(l) == 0 {
		return ""
	}
	return " AND " + strings.Join(l, " AND ")
}

// simple has the conditions that do not look at the text.
func (c cond) simple(f *filter.Filter) []string {
	return slices.Concat(c.sources(f), c.marks(f), c.kind(f))
}

// sources has the conditions for servers and applications. The tables are sorted by them, so all other logs cost nothing.
func (c cond) sources(f *filter.Filter) (out []string) {
	if len(f.Sources)+len(f.Hosts)+len(f.Groups) > 0 {
		hosts, others := []string{}, []string{} // others: who has a group that is not wanted
		if len(f.Groups) > 0 {
			for h, n := range f.Members() {
				if !f.Groups[n] {
					others = append(others, h)
				} else if !f.Hosts[h] && !f.Groups[0] {
					hosts = append(hosts, h)
				}
			}
		}
		if !f.Groups[0] || len(others) > 0 { // else it is everybody
			out = append(out, c.places(f, append(hosts, slices.Collect(maps.Keys(f.Hosts))...), others))
		}
	}
	if f.Host != "" {
		out = append(out, "host = "+c.par.text(f.Host))
	}
	return out
}

func (c cond) places(f *filter.Filter, hosts, others []string) string {
	var or []string
	if len(f.Sources) > 0 {
		var apps [][2]string
		for k := range f.Sources {
			apps = append(apps, k)
		}
		or = append(or, "(host, app) IN "+c.par.pairs(apps))
	}
	if f.Groups[0] {
		slices.Sort(others)
		or = append(or, "host NOT IN "+c.par.list(others))
	}
	if len(hosts) > 0 {
		slices.Sort(hosts)
		or = append(or, "host IN "+c.par.list(hosts))
	}
	return either(or...) // nothing: a group without servers
}

// marks has the conditions for level and facility.
func (c cond) marks(f *filter.Filter) (out []string) {
	if f.Levels != 0 {
		var l []string
		for i, name := range event.LevelNames {
			if f.Levels&(1<<i) != 0 {
				l = append(l, "'"+name+"'")
			}
		}
		out = append(out, "level IN ("+strings.Join(l, ", ")+")")
	}
	if f.Facility != 0 {
		out = append(out, "facility = "+strconv.Itoa(f.Facility-1))
	}
	return out
}

// kind has the condition for the error.
func (c cond) kind(f *filter.Filter) []string {
	if len(f.Faults) == 0 {
		return nil
	}
	l := make([]string, 0, len(f.Faults))
	for id := range f.Faults {
		l = append(l, strconv.FormatUint(id, 10))
	}
	return []string{"fault IN " + c.par.array("Array(UInt64)", l)}
}

// any asks for one of several lists of terms.
func (c cond) any(lists [][]filter.Term) string {
	var or, texts []string
	var q ask
	for _, all := range lists {
		if len(all) == 1 {
			if x, ok := c.exact(all[0]); ok { // these become one question
				q.add(x)
				texts = append(texts, all[0].Text)
				continue
			}
		}
		var and []string
		for _, t := range all {
			and = append(and, c.term(t))
		}
		or = append(or, both(and...))
	}
	if len(texts) > 0 {
		or = append(or, c.word(q, texts))
	}
	return either(or...)
}

const never = "0"

func both(l ...string) string {
	if slices.Contains(l, never) {
		return never
	}
	if len(l) == 1 {
		return l[0]
	}
	return "(" + strings.Join(l, " AND ") + ")"
}

func either(l ...string) string {
	l = slices.DeleteFunc(l, func(s string) bool { return s == never }) // next to it the index would not be used
	if len(l) == 0 {
		return never
	}
	if len(l) == 1 {
		return l[0]
	}
	return "(" + strings.Join(l, " OR ") + ")"
}

/* ---------- questions to the indexes ---------- */

// ask is a question that the indexes can answer alone. One of these must be there; if the lists are empty, nothing can be found.
type ask struct {
	ids   []string // numbers and ids
	names []string // other words
	parts []string // parts of them
}

func (q *ask) add(x ask) {
	q.ids, q.names, q.parts = append(q.ids, x.ids...), append(q.names, x.names...), append(q.parts, x.parts...)
}

// sql writes the question for one table.
func (c cond) sql(q ask) string {
	var or []string
	if c.archive {
		// ClickHouse uses these indexes only for about 30 conditions, therefore it should be as few as possible
		for _, w := range q.ids {
			or = append(or, "hasToken("+idsSQL+", "+c.par.text(w)+")")
		}
		if len(q.names) > 0 {
			var l []string
			for _, w := range q.names {
				l = append(l, "hasToken("+namesSQL+", "+c.par.text(w)+")")
			}
			or = append(or, both(c.inNames(q.names), either(l...)))
		}
		if len(q.parts) > 0 {
			or = append(or, c.inNames(q.parts))
		}
		return either(or...)
	}
	for _, p := range q.parts {
		if c.not && c.words != nil { // after NOT the index does not know parts
			if l, few := c.words(p); few {
				q.names = append(q.names, l...)
				continue
			}
			if ascii(p) && !hasDigit(p) && !onlyHex(p) { // too many words, but then no id has this part and the text itself tells the same
				or = append(or, c.oneOf([]string{p}))
				continue
			}
		}
		or = append(or, c.inNames([]string{p}))
	}
	if len(q.ids) > 0 {
		or = append(or, "hasAnyTokens("+idsSQL+", "+c.par.list(q.ids)+")")
	}
	if len(q.names) > 0 {
		or = append(or, "hasAnyTokens("+namesSQL+", "+c.par.list(q.names)+")")
	}
	return either(or...)
}

// inNames looks for parts of names.
func (c cond) inNames(parts []string) string {
	if len(parts) == 1 {
		return namesSQL + " LIKE " + c.par.text("%"+parts[0]+"%")
	}
	return "multiSearchAny(" + namesSQL + ", " + c.par.list(parts) + ")"
}

// word asks for one of some words. In the archive the text is compared first, because that is faster than the expressions of the indexes.
func (c cond) word(q ask, texts []string) string {
	if !c.archive || len(texts) > mostNeedles {
		return c.sql(q)
	}
	return both(c.oneOf(texts), c.sql(q))
}

const mostNeedles = 255 // of multiSearchAny

// oneOf looks for texts in the text itself.
func (c cond) oneOf(texts []string) string {
	c.read()
	if len(texts) > 1 {
		return "multiSearchAnyCaseInsensitive(concat(head, msg), " + c.par.list(texts) + ")"
	}
	p := c.par.text(texts[0])
	if c.texts > 2 {
		return "positionCaseInsensitive(concat(head, msg), " + p + ") > 0" // only one condition instead of two
	}
	return "(positionCaseInsensitive(msg, " + p + ") > 0 OR positionCaseInsensitive(head, " + p + ") > 0)" // a little faster
}

/* ---------- what is in a text ---------- */

// word is a piece of a text between characters that divide words.
type word struct {
	text        string
	left, right bool // the word is complete on this side, because something that divides words stands there
}

func split(s string) (out []word) {
	for i := 0; i < len(s); {
		if !filter.Letter(s[i]) {
			i++
			continue
		}
		j := i
		for j < len(s) && filter.Letter(s[j]) {
			j++
		}
		out = append(out, word{s[i:j], i > 0, j < len(s)})
		i = j
	}
	return out
}

const digits = "0123456789"

var longNumbers = regexp.MustCompile(`[0-9]{6,}`)

func ascii(s string) bool     { return strings.IndexFunc(s, func(r rune) bool { return r >= 0x80 }) < 0 }
func hasDigit(s string) bool  { return strings.ContainsAny(s, digits) }
func hasLetter(s string) bool { return strings.Trim(s, digits) != "" }

// onlyHex tells whether a word could be a part of an id like 3f404a1c or 0x7f3a.
func onlyHex(s string) bool { return strings.Trim(s, digits+"abcdefx") == "" }

// ends returns the Latin letters and digits at both ends of a word.
func ends(s string) (from, to string) {
	i, j := 0, len(s)
	for i < len(s) && s[i] < 0x80 {
		i++
	}
	for j > 0 && s[j-1] < 0x80 {
		j--
	}
	return s[:i], s[j:]
}

// letters returns the longest part without digits.
func letters(s string) (best string) {
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r >= '0' && r <= '9' }) {
		if len(p) > len(best) {
			best = p
		}
	}
	return best
}

/* ---------- one text ---------- */

func (c cond) term(t filter.Term) string {
	if q, ok := c.exact(t); ok {
		return c.word(q, []string{t.Text})
	}
	if t.Time { // the time at the start of the line is not in the index and has to be written out
		return c.contains("line", t)
	}
	where := "concat(head, msg)"
	if a := t.Text[0]; a == '.' || a == ',' || a < ' ' { // the mark that stands for the time at the start of a line may end like this
		where = textSQL
	}
	return both(c.order(c.hints(split(t.Text), t.Word, t.Any), c.contains(where, t))...)
}

// order puts the hints before the comparison of the text, which reads much more. In the archive it is the other way round: there the
// hints are only good for leaving out pieces, and comparing is faster.
func (c cond) order(hints []string, text string) []string {
	if c.archive {
		return append([]string{text}, hints...)
	}
	return append(hints, text)
}

// textSQL is the text without the time at the start.
const textSQL = "concat(substring(head, if(ascii(head) = 1, 6, 1)), msg)"

// exact finds a question that tells everything about a term. ok is false if the text itself must be compared.
func (c cond) exact(t filter.Term) (q ask, ok bool) {
	s := t.Text
	if w := split(s); t.Time || len(w) != 1 || w[0].text != s {
		return q, false
	}
	long, one := longNumbers.MatchString(s), []string{s}
	switch {
	case !ascii(s):
		if hasDigit(s) || strings.Contains(s, idSign) {
			return q, false
		}
		if t.Word {
			return ask{names: one}, true
		}
		if from, to := ends(s); from != "" && onlyHex(from) || to != "" && onlyHex(to) { // the letters may belong to an id that goes on
			return q, false
		}
		if c.archive {
			return ask{parts: one}, true
		}
		if c.words != nil { // the index itself knows only parts with Latin letters
			if l, few := c.words(s); few {
				return ask{names: l}, true
			}
		}
		return q, false
	case t.Any && (hasDigit(s) || onlyHex(s)): // may stand inside an id. There are so many ids that reading the text is not slower.
		return q, false
	case filter.IsID(s):
		if t.Word || long { // no other word has a long number
			return ask{ids: one}, true
		}
		return ask{ids: one, parts: one}, true
	case long:
		return q, false
	case t.Word:
		return ask{names: one}, true
	}
	return ask{parts: one}, true
}

type hint struct {
	value int // how much it is likely to leave out
	ask
}

// best writes the questions that leave out the most.
func (c cond) best(l []hint) (out []string) {
	slices.SortStableFunc(l, func(a, b hint) int { return b.value - a.value })
	for _, h := range l[:min(len(l), c.most())] {
		if q := h.ask; c.archive { // a part of a word is one condition, a whole word would be two
			q.parts, q.names = slices.Concat(q.parts, q.names), nil
			h.ask = q
		}
		out = append(out, c.sql(h.ask))
	}
	return out
}

// most is how many hints a text may have. In the archive all of them together must stay below the limit of ClickHouse.
func (c cond) most() int {
	if c.archive && c.texts > 1 {
		return max(1, 5-c.texts)
	}
	return maxHints
}

// hints are conditions that every line with this text fulfils. all: the text has only whole words. any: it may stand inside an id.
func (c cond) hints(words []word, all, any bool) []string {
	var l []hint
	for _, w := range words {
		s, whole, one := w.text, w.left && w.right || all, []string{w.text}
		switch {
		case !ascii(s):
			if whole && !hasDigit(s) && !strings.Contains(s, idSign) {
				l = append(l, hint{len(s), ask{names: one}})
			}
		case whole && filter.IsID(s):
			l = append(l, hint{50 + len(s), ask{ids: one}})
		case whole && !longNumbers.MatchString(s):
			l = append(l, hint{2*len(s) + 3, ask{names: one}})
		case any && !whole:
			if p := letters(s); !onlyHex(p) {
				l = append(l, hint{2 * len(p), ask{parts: []string{p}}})
			}
		// From here on the word stands at an end of the text and may go on, but not everything can follow, see filter.Side.
		case longNumbers.MatchString(s):
			if filter.IsID(s) && hasLetter(s) {
				break
			}
			for _, n := range longNumbers.FindAllString(s, -1) {
				l = append(l, hint{50 + len(n), ask{ids: []string{n}}})
			}
		case filter.IsID(s):
			l = append(l, hint{len(s), ask{ids: one, parts: one}})
		case !onlyHex(s): // otherwise it could be the beginning of an id
			l = append(l, hint{2 * len(s), ask{parts: one}})
		}
	}
	return c.best(l)
}

const other = `[^0-9A-Za-z\x{80}-\x{10FFFF}]` // what divides words

// contains compares the text itself.
func (c cond) contains(where string, t filter.Term) string {
	c.read()
	s := "positionCaseInsensitive(" + where + ", " + c.par.text(t.Text) + ") > 0"
	before, after := t.Before.Before(), t.After.After()
	if t.Word && filter.Letter(t.Text[0]) {
		before = "(?:^|" + other + ")"
	}
	if t.Word && filter.Letter(t.Text[len(t.Text)-1]) {
		after = "(?:$|" + other + ")"
	}
	if before == "" && after == "" {
		return s
	}
	re := regexp.MustCompile("[a-z]").ReplaceAllStringFunc(regexp.QuoteMeta(t.Text), func(l string) string { return "[" + l + strings.ToUpper(l) + "]" })
	return both(s, "match(toValidUTF8("+where+"), "+c.par.text(before+re+after)+")") // a broken character would fit to nothing
}

/* ---------- regular expressions ---------- */

// pattern asks for a regular expression. Its fixed parts are looked for in the indexes first.
func (c cond) pattern(f *filter.Filter) []string {
	c.read()
	var l []hint
next:
	for _, list := range f.Needs {
		if len(list) == 1 {
			for _, w := range split(list[0]) {
				if h := fixed(w); h.value > 0 {
					l = append(l, h)
				}
			}
			continue
		}
		var or hint // the best word of every alternative
		for _, s := range list {
			var best hint
			for _, w := range split(s) {
				if h := fixed(w); h.value > best.value {
					best = h
				}
			}
			if best.value == 0 {
				continue next
			}
			or.add(best.ask)
			or.value = max(1, min(best.value, max(or.value, best.value))-len(list))
		}
		l = append(l, or)
	}
	where := textSQL
	if f.Whole {
		where = "line"
	}
	// In ClickHouse a dot is also a line break, unless told otherwise, and it is never a broken character, as in a line that was cut off.
	return c.order(c.best(l), fmt.Sprintf("match(toValidUTF8(%s), %s)", where, c.par.text("(?-s)"+f.Pattern)))
}

// fixed finds a question for a word that stands in a regular expression. On an open side the expression may go on with anything.
func fixed(w word) hint {
	s, whole := w.text, w.left && w.right
	switch {
	case !ascii(s):
		return hint{}
	case whole && filter.IsID(s):
		return hint{50 + len(s), ask{ids: []string{s}}}
	case whole && !longNumbers.MatchString(s):
		return hint{2*len(s) + 3, ask{names: []string{s}}}
	}
	// without digits, because they could belong to a longer number, and with a letter that no id has
	if s = letters(s); len(s) < 3 || onlyHex(s) {
		return hint{}
	}
	return hint{2 * len(s), ask{parts: []string{s}}}
}
