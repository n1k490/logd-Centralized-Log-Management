package store

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"logd/internal/event"
	"logd/internal/filter"
)

// Nothing that people type may stand in the statement itself.
func TestWhere(t *testing.T) {
	secret := []string{"Neil", "neil", "DROP", "drop", "a'b", "x|y", "10.0.0.1", "ვადა", "tables", "50"}
	for _, f := range []filter.Filter{
		{Sources: map[[2]string]bool{{"10.0.0.1", "a'b"}: true, {"h", "x|y"}: true}, Levels: 1<<event.Error | 1<<event.Fatal, Facility: 1, Text: `O'Neil | \d "x'); DROP" ვადა`, Not: "'; drop tables | 21:50 | \"21:50\" "},
		{Text: `(O'Neil|DROP) [0-9]+ ვადა`, Regex: true, Not: "tables"},
		{Text: `^O'Neil`, Regex: true, Levels: 1<<event.Error | 1<<event.Fatal, Facility: 1},
	} {
		if err := f.Prepare(); err != nil {
			t.Fatal(err)
		}
		for _, archive := range []bool{false, true} {
			par := values{}
			sql := cond{par: par, archive: archive}.where(&f)
			for _, s := range secret {
				if strings.Contains(strings.ReplaceAll(sql, "p50", ""), s) {
					t.Errorf("%q is in %s", s, sql)
				}
			}
			for k := range par {
				if !strings.Contains(sql, "{"+k+":String}") && !strings.Contains(sql, "{"+k+":Array(") {
					t.Errorf("%s is not used in %s", k, sql)
				}
			}
			if f.Levels != 0 && (!strings.Contains(sql, "level IN ('ERROR', 'FATAL')") || !strings.Contains(sql, "facility = 0")) {
				t.Error(sql)
			}
			if strings.Count(sql, "(") != strings.Count(sql, ")") {
				t.Error("brackets:", sql)
			}
		}
	}
	if s := (cond{par: values{}}).where(&filter.Filter{}); s != "" {
		t.Error(s)
	}
}

func TestSources(t *testing.T) {
	groups := map[string]int{"a": 1, "b": 1, "c": 2, "d'": 3}
	app := map[[2]string]bool{{"x", "y"}: true}
	for _, c := range []struct {
		f    filter.Filter
		want string
		par  []string
	}{
		{filter.Filter{Hosts: map[string]bool{"a": true, "'": true}}, " AND host IN {}", []string{`['\'','a']`}},
		{filter.Filter{Groups: map[int]bool{1: true}}, " AND host IN {}", []string{"['a','b']"}},
		{filter.Filter{Groups: map[int]bool{1: true, 3: true}, Hosts: map[string]bool{"z": true}}, " AND host IN {}", []string{`['a','b','d\'','z']`}},
		{filter.Filter{Groups: map[int]bool{1: true}, Sources: app}, " AND ((host, app) IN {} OR host IN {})", []string{"[('x','y')]", "['a','b']"}},
		{filter.Filter{Groups: map[int]bool{0: true}}, " AND host NOT IN {}", []string{`['a','b','c','d\'']`}},
		{filter.Filter{Groups: map[int]bool{0: true, 1: true}, Hosts: map[string]bool{"c": true}}, " AND (host NOT IN {} OR host IN {})", []string{`['c','d\'']`, "['c']"}},
		{filter.Filter{Groups: map[int]bool{0: true, 1: true, 2: true, 3: true}, Sources: app}, "", nil},
		{filter.Filter{Groups: map[int]bool{4: true}}, " AND 0", nil},
		{filter.Filter{Groups: map[int]bool{4: true}, Host: "h"}, " AND 0 AND host = {}", []string{"h"}},
		{filter.Filter{Groups: map[int]bool{4: true}, Sources: app}, " AND (host, app) IN {}", []string{"[('x','y')]"}},
	} {
		c.f.Grouped = func() map[string]int { return groups }
		par := values{}
		sql := cond{par: par}.where(&c.f)
		var got []string
		for i := range len(par) {
			for k, v := range par {
				if strings.HasSuffix(k, strconv.Itoa(i)) {
					got = append(got, v)
				}
			}
		}
		if s := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(sql, "{}"); s != c.want || !slices.Equal(got, c.par) {
			t.Errorf("%+v\n%s %q", c.f, sql, got)
		}
	}
}

func TestQuestions(t *testing.T) {
	for _, x := range []struct{ text, fast, archive string }{
		{"payment", "name~", "each name~"},
		{`"payment"`, "name", "each name~ name"},
		{"404", "id name~", "each id name~"},
		{`"404"`, "id", "each id"},
		{"7203142", "id", "each id"},
		{"720314*", "text", "text"},
		{"dead*", "text", "text"},
		{"a5*", "text", "text"},
		{"paym*", "name~", "each name~"},
		{"ვადა", "text", "each name~"},
		{`"ვადა"`, "name", "each name~ name"},
		{"ვადა5", "text word", "text word"},
		{"id=7203142", "id name~ text word", "id name~ text word"},
		{"id=7203142*", "name~ text", "name~ text"},
		{"a=7203142;", "id text", "id text"},
		{"order7203142", "id text word", "id text word"},
		{`"order=7203142"`, "id name text word", "id name~ text word"},
		{"21:50", "line word", "line word"},
		{`"21:50"`, "line word", "line word"},
		{"--", "text", "text"},
		{", error", "name~ mark", "each name~ mark"},
	} {
		f := filter.Filter{Text: x.text}
		f.Prepare()
		for i, want := range []string{x.fast, x.archive} {
			sql := cond{par: values{}, archive: i == 1}.where(&f)
			var got []string
			for _, k := range [][2]string{
				{"positionCaseInsensitive(msg,", "each"}, {idsSQL + " LIKE", "id~"}, {"hasAnyTokens(" + idsSQL, "id"}, {"hasToken(" + idsSQL, "id"},
				{namesSQL + " LIKE", "name~"}, {"hasAnyTokens(" + namesSQL, "name"}, {"hasToken(" + namesSQL, "name"},
				{"positionCaseInsensitive(concat(head, msg),", "text"}, {"positionCaseInsensitive(" + textSQL, "mark"}, {"positionCaseInsensitive(line,", "line"}, {"AND match(", "word"},
			} {
				if strings.Contains(sql, k[0]) {
					got = append(got, k[1])
				}
			}
			if s := strings.Join(got, " "); s != want {
				t.Errorf("%s: %s, want %s\n%s", x.text, s, want, sql)
			}
		}
	}
	for text, want := range map[string]string{
		`took [5-9]\d\d ms`: "%took%", `\w+Exception`: "%exception%", `(timeout|refused) id=\d+`: "%refused% %timeout%", `x=404;`: "404", `task-17\d`: "%task%", `dead|beef`: "", `order12\d+`: "%order%", `^took`: "", `user_name=5`: "%user% name",
	} {
		f := filter.Filter{Text: text, Regex: true}
		if err := f.Prepare(); err != nil {
			t.Fatal(err)
		}
		c := cond{par: values{}}
		c.where(&f)
		var got []string
		for i := range len(c.par) {
			v := c.par["p"+strconv.Itoa(i)] + strings.Trim(c.par[listName+strconv.Itoa(i)], "[']")
			if !strings.HasPrefix(v, "(?-s)") {
				got = append(got, v)
			}
		}
		slices.Sort(got)
		if s := strings.Join(got, " "); s != want {
			t.Errorf("%s: %q, want %q", text, s, want)
		}
	}
}

func TestEnds(t *testing.T) {
	for in, want := range map[string]string{"ვადაff": " ff", "abვადა": "ab ", "xვაy": "x y", "ვადა": " ", "aვbდc": "a c"} {
		if a, b := ends(in); a+" "+b != want {
			t.Errorf("%s: %q %q", in, a, b)
		}
	}
}
