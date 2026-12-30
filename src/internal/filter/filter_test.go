package filter

import (
	"fmt"
	"math/rand"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"
	"time"

	"logd/internal/event"
)

func TestIndex(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	letters := "aAbBé"
	for range 200000 {
		mk := func(n int) string {
			var b strings.Builder
			for range r.Intn(n) {
				b.WriteByte(letters[r.Intn(len(letters))])
			}
			return b.String()
		}
		s, w := mk(14), Lower(mk(5))
		if got, want := index(s, w), strings.Index(Lower(s), w); got != want {
			t.Fatalf("index(%q, %q) = %d, want %d", s, w, got, want)
		}
	}
	if index("სესიას ვადა გაუვიდა", "ვადა") < 0 || index("სესია", "ვადა") >= 0 {
		t.Error("Georgian")
	}
	big := strings.Repeat("E", 1<<20)
	start := time.Now()
	index(big, "error")
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("slow on a large text: %v", d)
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]string{
		"":                                "",
		"  |  | ":                         "",
		"payment Failed":                  "payment+failed",
		"a | b c|d":                       "a / b+c / d",
		`"Payment failed" id=5`:           "[payment failed]+id=5",
		`"a|b" | c`:                       "[a|b] / c",
		`"status":500`:                    `"status":500`,
		`{"user":"nika", "id":5}`:         `{"user":"nika",+"id":5}`,
		`"POST /x HTTP/1.1" 502 "-"`:      "[post /x http/1.1]+502+[-]",
		`say "hello`:                      `say+"hello`,
		`""`:                              `""`,
		`" "`:                             `"+"`,
		`" x "`:                           "[x]",
		"სესია  ვადა":                     "სესია+ვადა",
		"a\u00a0b\tc":                     "a+b+c",
		"21:50 2026-12-28 12:x 2026-x ab": "21:50*+2026-12-28*+12:x+2026-x+ab",
		`"21:50:12,123 ERROR"`:            "[21:50:12,123 error*]",
	} {
		var l []string
		for _, all := range Parse(in) {
			var a []string
			for _, x := range all {
				s := x.Text
				if x.Time {
					s += "*"
				}
				if x.Word {
					s = "[" + s + "]"
				}
				if x.Any {
					s += "~"
				}
				a = append(a, s)
			}
			l = append(l, strings.Join(a, "+"))
		}
		if got := strings.Join(l, " / "); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}

func TestMatch(t *testing.T) {
	msg := "2026-12-28 21:50:12,404 ERROR [ge.app.PaymentService] (default task-7) Payment FAILED id=7203142 card_no სესია"
	e := &event.Event{Host: "10.0.0.1", App: "jboss", Level: event.Error, Facility: 21, Msg: msg, Clock: 23}
	src := func(h, a string) map[[2]string]bool { return map[[2]string]bool{{h, a}: true} }
	groups := func() map[string]int { return map[string]int{"10.0.0.1": 2, "10.0.0.5": 1} }
	for _, c := range []struct {
		f    Filter
		want bool
	}{
		{Filter{}, true},
		{Filter{Sources: src("10.0.0.1", "jboss")}, true},
		{Filter{Sources: src("10.0.0.1", "nginx")}, false},
		{Filter{Hosts: map[string]bool{"10.0.0.1": true}}, true},
		{Filter{Hosts: map[string]bool{"10.0.0.2": true}}, false},
		{Filter{Hosts: map[string]bool{"10.0.0.2": true}, Sources: src("10.0.0.1", "jboss")}, true},
		{Filter{Hosts: map[string]bool{"10.0.0.1": true}, Host: "10.0.0.2"}, false},
		{Filter{Groups: map[int]bool{2: true}, Grouped: groups}, true},
		{Filter{Groups: map[int]bool{1: true}, Grouped: groups}, false},
		{Filter{Groups: map[int]bool{0: true}, Grouped: groups}, false},
		{Filter{Groups: map[int]bool{0: true}}, true}, // nobody has a group
		{Filter{Groups: map[int]bool{-1: true}}, false},
		{Filter{Groups: map[int]bool{1: true}, Grouped: groups, Hosts: map[string]bool{"10.0.0.1": true}}, true},
		{Filter{Host: "10.0.0.1"}, true},
		{Filter{Host: "10.0.0.2"}, false},
		{Filter{Levels: 1 << event.Error}, true},
		{Filter{Levels: 1 << event.Info}, false},
		{Filter{Facility: 22}, true},
		{Filter{Facility: 1}, false},
		{Filter{Text: "payment failed"}, true},
		{Filter{Text: "failed payment"}, true}, // any order
		{Filter{Text: `"payment failed"`}, true},
		{Filter{Text: `"failed payment"`}, false},
		{Filter{Text: "failed nothing"}, false},
		{Filter{Text: "nothing | failed"}, true},
		{Filter{Text: "nothing payment | nobody"}, false},
		{Filter{Text: "aymentserv"}, true},
		{Filter{Text: `"aymentserv"`}, false},
		{Filter{Text: `"paymentservice"`}, true},
		{Filter{Text: `"payment"`}, true}, // the second one is a whole word
		{Filter{Text: `"card"`}, true},    // _ divides words
		{Filter{Text: `"სესია"`}, true},
		{Filter{Text: `"სესი"`}, false},
		{Filter{Text: "სესი"}, true},
		{Filter{Text: `"id=7203142"`}, true},
		{Filter{Text: `"id=720314"`}, false},
		{Filter{Text: `"=7203142"`}, true},
		{Filter{Text: "7203142"}, true},
		{Filter{Text: "720314"}, false}, // a part of a number
		{Filter{Text: "720314*"}, true},
		{Filter{Text: "=720314"}, false},
		{Filter{Text: "=720314*"}, true},
		{Filter{Text: "404"}, false}, // the milliseconds are not a text
		{Filter{Text: `"404"`}, false},
		{Filter{Text: "2026"}, false},
		{Filter{Text: "21:50"}, true},
		{Filter{Text: "2026-12-28"}, true},
		{Filter{Text: "21:50:12,404 error"}, true},
		{Filter{Text: `payment\s+failed id=\d`, Regex: true}, true},
		{Filter{Text: `^payment`, Regex: true}, false},
		{Filter{Text: `^2026.*FAILED`, Regex: true}, true},
		{Filter{Text: `50:\d\d,`, Regex: true}, false}, // only a complete piece of a time looks at the time
		{Filter{Text: `21:50:\d\d,`, Regex: true}, true},
		{Filter{Text: `\b404\b`, Regex: true}, false},
		{Filter{Text: `task-[0-9]+`, Regex: true}, true},
		{Filter{Not: "ping|FAILED"}, false},
		{Filter{Not: "ping failed"}, true}, // needs both
		{Filter{Not: "ping"}, true},
		{Filter{Not: " | "}, true},
	} {
		if err := c.f.Prepare(); err != nil {
			t.Fatal(err)
		}
		if got := c.f.Match(e); got != c.want {
			t.Errorf("%+v: %v", c.f, got)
		}
	}
	for text, want := range map[string]string{"(": "missing closing ): `(`", "x{2,1}": "invalid repeat count: `{2,1}`"} {
		f := Filter{Text: text, Regex: true}
		if err := f.Prepare(); err == nil || err.Error() != want {
			t.Errorf("%q: %v", text, err)
		}
	}
}

func TestNumbersAndIDs(t *testing.T) {
	for _, c := range []struct {
		text string
		yes  string // lines that match, separated by |
		no   string
	}{
		{"404", "a 404 b|404|x=404,|404ms|http404|a_404_b|№404|404ლარი|jsr404x|a0x404", "1404|4041|3f404a1c|0x404|40a4|abc404def0"},
		{`"404"`, "a 404 b|404|a_404_b|№404|404ლარი", "1404|404ms|http404|3f404a1c"},
		{"404*", "1404|4041|3f404a1c|404ms|404", "40|4 04"},
		{"7203142", "7203142|order7203142|7203142gel|id_7203142|x7203142y", "17203142|72031421|order72031425|ab7203142cd"},
		{`"7203142"`, "7203142|order7203142|7203142gel|№7203142", "17203142|72031421|ab7203142cd"},
		{"order72", "order72|order72031|myorder72x", "order7203142|order720314"},
		{"order", "order7203142|myorders|ORDER", "orde r"},
		{`"order"`, "order|an order 5|order_5|order-7203142", "order7203142|orders|orderს"},
		{"dead", "dead|deadlock|undead|dead_1", "3dead1|dead5|0x1dead"},
		{"ab12", "ab12|xab12|ab12x|№ab12", "ab123|fab12|0xab12"},
		{"0x7f3a", "0x7f3a|at 0x7F3A,", "0x7f3a1|7f3a"},
		{"8b9b1d64-6828", "id=8b9b1d64-6828-8d78", "18b9b1d64-6828|8b9b1d64-68281"},
		{"task-17", "task-17|task-17)|my task-17y|task-17bytes", "task-173|task-1734567|task-17ab|task-17x"},
		{"took=15", "took=15|took=15ms|took=15 ms|timetook=15", "took=150|took=150ms|took=15ab"},
		{"=0", "a=0|a=0;", "a=00|a=0x7f3a"},
		{"task-17*", "task-173|task-17", "task-1"},
		{"10.1.2.3", "10.1.2.3:80|10.1.2.3|ip10.1.2.3", "10.1.2.39|110.1.2.3|10.1.2.3a"},
		{"თანხა", "თანხა500|თანხა", "თან ხა"},
		{`"თანხა"`, "თანხა|(თანხა)", "თანხა500|თანხამ"},
	} {
		f := Filter{Text: c.text}
		f.Prepare()
		for i, list := range []string{c.yes, c.no} {
			for _, line := range strings.Split(list, "|") {
				if got := f.Match(&event.Event{Msg: line}); got != (i == 0) {
					t.Errorf("%s in %q: %v", c.text, line, got)
				}
			}
		}
	}
	// the expression of the database and the functions must agree on what an id is
	re, r := regexp.MustCompile("^(?:"+IDs+")$"), rand.New(rand.NewSource(5))
	for range 300000 {
		b := make([]byte, 1+r.Intn(7))
		for i := range b {
			b[i] = "0123abf0xg"[r.Intn(10)]
		}
		if w := string(b); IsID(w) != (re.MatchString(w)) {
			t.Fatalf("%q: %v", w, IsID(w))
		}
	}
}

// The database asks with expressions, the live page with functions.
func TestSides(t *testing.T) {
	r := rand.New(rand.NewSource(6))
	part := func() string {
		b := make([]byte, r.Intn(6))
		for i := range b {
			b[i] = "0123abfxXgkZ -_"[r.Intn(15)]
		}
		return string(b)
	}
	for _, x := range []Side{Free, NoDigit, Complete} {
		before, after := regexp.MustCompile(x.Before()+"$"), regexp.MustCompile("^"+x.After())
		for range 100000 {
			a, b := part(), part()
			if x.before(a, len(a)) != before.MatchString(a) {
				t.Fatalf("%d before: %q", x, a)
			}
			if x.after(b, 0) != after.MatchString(b) {
				t.Fatalf("%d after: %q", x, b)
			}
		}
	}
}

func TestNeeds(t *testing.T) {
	for in, want := range map[string]string{
		`took [5-9]\d\d ms`:                 "took  &  ms",
		`payment`:                           "payment",
		`\w+Exception`:                      "exception",
		`(error|errno) 5`:                   "errno 5/error 5",
		`timeout|refused`:                   "refused/timeout",
		`timeout|\d+`:                       "",
		`timeout.*x|refused \d+ times`:      "refused /timeout",
		`a.*b`:                              "a & b",
		`(abc)+x?yz*`:                       "abc & xy/y",
		`(abc)*`:                            "",
		`(ab){2}c`:                          "ababc",
		`[ab]c`:                             "ac/bc",
		`[a-z]c`:                            "c",
		`\bid=(\d+)\b`:                      "id=",
		`(?-i)CASE`:                         "case",
		`გადა\d`:                            "",
		`"status":5\d\d`:                    `"status":5`,
		`.`:                                 "",
		`x{0,3}`:                            "",
		`x{2,3}y`:                           "x & y",
		`(GET|POST|PUT) /api/(a|b|c|d|e|f)`: "get /api//post /api//put /api/",
	} {
		f := Filter{Text: in, Regex: true}
		if err := f.Prepare(); err != nil {
			t.Fatal(err)
		}
		var l []string
		for _, set := range f.Needs {
			slices.Sort(set)
			l = append(l, strings.Join(set, "/"))
		}
		if got := strings.Join(l, " & "); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// Whatever the expression is: a line that matches must have one text of every list.
func TestNeedsAlways(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	var expr func(depth int) string
	expr = func(depth int) string {
		if depth == 0 {
			return []string{"a", "b", "K", "s", "ab", "ba", ".", `\w`, "[ab]", "[^a]", "", `\b`, "$", "ბ"}[r.Intn(14)]
		}
		x, y := expr(depth-1), expr(depth-1)
		switch r.Intn(8) {
		case 0:
			return "(" + x + "|" + y + ")"
		case 1:
			return "(" + x + ")*" + y
		case 2:
			return "(" + x + ")+" + y
		case 3:
			return "(" + x + ")?" + y
		case 4:
			return fmt.Sprintf("(?:%s){%d,3}%s", x, r.Intn(3), y)
		case 5:
			return fmt.Sprintf("(%s){2}%s", x, y)
		}
		return x + y
	}
	matched, helped := 0, 0
	for range 40000 {
		p := "(?i)" + expr(1+r.Intn(4))
		re, err := regexp.Compile(p)
		if err != nil {
			continue
		}
		tree, _ := syntax.Parse(p, syntax.Perl)
		lists := needs(tree)
		if len(lists) > 0 {
			helped++
		}
		for range 6 {
			var b strings.Builder
			for range r.Intn(9) {
				b.WriteString([]string{"a", "b", "B", "k", "S", "ბ", "Ბ", " "}[r.Intn(8)])
			}
			s := b.String()
			if !re.MatchString(s) {
				continue
			}
			matched++
			for _, set := range lists {
				if !slices.ContainsFunc(set, func(x string) bool { return strings.Contains(Lower(s), x) }) {
					t.Fatalf("%s matches %q, but none of %q is there", p, s, set)
				}
			}
		}
	}
	if matched < 20000 || helped < 5000 {
		t.Fatal(matched, helped)
	}
}

func FuzzPrepare(f *testing.F) {
	f.Add(`a "b c" | d`, `x|y`, false)
	f.Add(`(a|b)+c`, ``, true)
	f.Fuzz(func(t *testing.T, text, not string, re bool) {
		x := Filter{Text: text, Not: not, Regex: re}
		if x.Prepare() == nil {
			x.Match(&event.Event{Msg: "2026-12-28 21:50:12,404 " + text, Clock: 23})
		}
	})
}

func BenchmarkMatch(b *testing.B) {
	e := &event.Event{Clock: 23, Msg: "2026-12-28 21:50:12,123 INFO  [org.jboss.as.ejb3.Payment] (default task-12) request accepted id=8b9b1d64-6828-8d78 user=nika"}
	f := Filter{Text: "requestid | failed payment"}
	f.Prepare()
	for b.Loop() {
		f.Match(e)
	}
}

// Looking for the fixed texts first must not change what an expression finds.
func TestQuick(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	parts := []string{"pay", "Ment", "404", " ", "id=", "сеть", "სესია", ".", "-", "timeout", "a", "B", "\n", "21:50:12"}
	pieces := []string{"pay", "MENT", "(ment)?", "[ab]", "[a-z]+", `\d+`, `\b`, ".*", "(?:pay|time)", "(a|b|timeout)", "сеть", "სესია", `\s`, "^", "$", "(?-i:Ment)", "x{0}", "a{2}", "(id=)+", "[^p]", "(?s).", "21:5"}
	of := func(l []string, n int) string {
		var b strings.Builder
		for range 1 + r.Intn(n) {
			b.WriteString(l[r.Intn(len(l))])
		}
		return b.String()
	}
	found := 0
	for range 60000 {
		f := Filter{Regex: true, Text: of(pieces, 5)}
		if f.Prepare() != nil {
			continue
		}
		for range 5 {
			s := of(parts, 8)
			if want := f.re.MatchString(s); f.Fits(s) != want {
				t.Fatalf("%q in %q: %v, needs %q", f.Text, s, want, f.quick)
			} else if want {
				found++
			}
		}
	}
	if found < 10000 {
		t.Error("only", found, "matches")
	}
}
