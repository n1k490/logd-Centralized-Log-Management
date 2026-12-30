package store

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"logd/internal/event"
	"logd/internal/filter"
)

// testDB opens a new database on a real ClickHouse server:
//
//	LOGD_TEST_CLICKHOUSE=http://user:password@127.0.0.1:8123 go test ./internal/store
func testDB(t *testing.T) *DB {
	addr := os.Getenv("LOGD_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("LOGD_TEST_CLICKHOUSE is not set")
	}
	u, err := url.Parse(addr)
	if err != nil {
		t.Fatal(err)
	}
	pass, _ := u.User.Password()
	db := NewDB(u.Scheme+"://"+u.Host, u.User.Username(), pass, fmt.Sprintf("logd_test_%d", time.Now().UnixNano()), "")
	drop := func() { db.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db.Name+" SYNC", nil) }
	t.Cleanup(drop)
	if err := db.Setup(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

func (d *DB) put(t *testing.T, evs []*event.Event) {
	t.Helper()
	var b TextBlock
	for _, e := range evs {
		b.Add(e, Place{Policy: 1, Part: uint32(e.Recv / 86400_000 * 86400), Step: 24})
	}
	if err := d.Insert(context.Background(), fmt.Sprint(evs[0].ID), [][]byte{b.Native()}); err != nil {
		t.Fatal(err)
	}
}

// Lines that are as nasty as possible for word indexes. Only two characters are left out, because regular expressions take them for
// k and s when the case does not matter, and the index does not: the sign for Kelvin and the old long s.
type nasty struct{ *rand.Rand }

func (r nasty) of(l []string) string { return l[r.IntN(len(l))] }

var (
	bits  = strings.Fields("a b c d e f g x z ab fe cafe dead beef pay ment payment Payment PAYMENT service Service Exception NullPointerException timeout Timeout refused id ID user seq ORA order card ge java lang http https სესია ვადა გაუვიდა ᲡᲔᲡᲘᲐ данные ДАННЫЕ äöü É 😀 0x 0X 0 1 5 12 42 404 500 2026 14042 123456 7203142 1234567 00001 3f404a1c 8b9b1d64 0x7f3a e5 5e 1a2b3c4d5e6f ffffff 21:50 21:50:12 12-28 2026-12-28 10.20.40.80 № _ __")
	glue  = []string{"", "", "", " ", " ", " ", "  ", ".", ",", "=", ":", "-", "_", "/", "\"", "'", "(", ")", "[", "]", "|", "*", "%", "\\", "$", "\n", "\t", "\x00", "\x01", "\xff", "+", "{", "}", ";", "#"}
	heads = []string{"", "", "2006-01-02 15:04:05,000 INFO  [ge.app.Pay404] (default task-12) ", "2006-01-02T15:04:05.000Z07:00  WARN 4242 --- [nio-8080-exec-3] g.a.PayController : ", "2006-01-02 15:04:05 ERROR ", "[2006-01-02 15:04:05] production.ERROR: ", "2006-01-02 15:04:05.000"}
)

func (r nasty) text(n int) string {
	var b strings.Builder
	for range 1 + r.IntN(n) {
		b.WriteString(r.of(bits))
		b.WriteString(r.of(glue))
	}
	return b.String()
}

func (r nasty) event(id uint64, ts int64) *event.Event {
	e := &event.Event{ID: id, TS: ts, Recv: ts + r.Int64N(3000), Host: r.of([]string{"10.0.0.1", "10.0.0.2"}), App: r.of([]string{"jboss", "nginx", "it's"}), Facility: uint8(r.IntN(24)), Level: event.Level(r.IntN(6)), Logger: r.of([]string{"", "ge.app.Pay404"})}
	head := time.UnixMilli(ts).In(time.FixedZone("", 4*3600)).Format(r.of(heads))
	e.Msg = head + r.text(12)
	if e.Head = uint16(len(head)); r.IntN(5) == 0 {
		e.Head = 0
	}
	n, _, _, _ := event.Clock(e.Msg[:e.Head], ts)
	e.Clock = uint8(n)
	if e.Level >= event.Error && r.IntN(4) > 0 {
		e.Fault = kinds[r.IntN(len(kinds))]
	}
	return e
}

var kinds = []uint64{7, 0xab, 1<<63 + 5, 1<<64 - 1}

func (r nasty) kinds() map[uint64]bool {
	return map[uint64]bool{kinds[r.IntN(len(kinds))]: true, kinds[r.IntN(len(kinds))]: true}
}

func (r nasty) swap(s string) string { // small and capital letters
	b := []byte(s)
	for i, c := range b {
		if r.IntN(3) == 0 && (c|32) >= 'a' && (c|32) <= 'z' {
			b[i] = c ^ 32
		}
	}
	return string(b)
}

// term makes something to search for, usually from a real line.
func (r nasty) term(evs []*event.Event) string {
	s := r.text(2)
	if r.IntN(5) > 0 {
		s = evs[r.IntN(len(evs))].Msg
		if i := strings.IndexByte(s, ' '); i > 0 && r.IntN(4) > 0 {
			s = s[i:] // the time at the start is found often enough
		}
		i := r.IntN(len(s))
		s = s[i:min(len(s), i+1+r.IntN([]int{3, 8, 20, 60}[r.IntN(4)]))]
		if words := strings.FieldsFunc(s, func(c rune) bool { return c < 0x80 && !filter.Letter(byte(c)) }); len(words) > 0 && r.IntN(2) == 0 {
			s = r.of(words)
		}
	}
	if s = strings.TrimSpace(strings.ReplaceAll(s, "|", "")); s == "" {
		s = "payment"
	}
	switch r.IntN(8) {
	case 0, 1:
		s = `"` + s + `"`
	case 2:
		s += "*"
	case 3:
		s = "*" + s
	case 4:
		s = r.swap(s)
	}
	return s
}

func (r nasty) filter(evs []*event.Event) filter.Filter {
	var f filter.Filter
	for ok := false; !ok; {
		f = filter.Filter{}
		switch r.IntN(4) {
		case 0:
			f.Regex = true
			s := r.term(evs)
			f.Text = r.of([]string{`\b` + s, s + `\b`, s + `\d+`, `(?:` + s + `|` + r.term(evs) + `)`, `^` + s, s + `$`, s, `(?s)` + s + `.*` + r.term(evs), `(?-i)` + s, `[^a-z]` + s + `?`, `\w+` + s, s + `\s+\S`})
		default:
			f.Text = r.term(evs)
			for r.IntN(3) == 0 {
				f.Text += r.of([]string{" ", " ", " | "}) + r.term(evs)
			}
		}
		if r.IntN(5) == 0 {
			f.Not = r.term(evs)
		}
		if r.IntN(6) == 0 {
			f.Levels = uint8(1 + r.IntN(63))
		}
		if r.IntN(12) == 0 {
			f.Facility = 1 + r.IntN(24)
		}
		if r.IntN(8) == 0 {
			f.Sources = map[[2]string]bool{{"10.0.0.1", "jboss"}: true, {"10.0.0.2", "it's"}: true}
		}
		switch r.IntN(14) {
		case 0:
			f.Hosts = map[string]bool{r.of([]string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}): true}
		case 1: // the groups of two servers, or of one, or an empty group
			f.Groups = map[int]bool{r.IntN(4): true}
		case 2:
			f.Groups = map[int]bool{0: true, 2: true}
		}
		members := map[string]int{"10.0.0.1": 1, "10.9.9.9": 2}
		if r.IntN(3) == 0 {
			members = map[string]int{"10.0.0.1": 1, "10.0.0.2": 2}
		}
		f.Grouped = func() map[string]int { return members }
		if r.IntN(12) == 0 {
			f.Host = "10.0.0.2"
		}
		if r.IntN(8) == 0 {
			f.Faults = r.kinds()
		}
		ok = f.Prepare() == nil && utf8Valid(f.Text) && utf8Valid(f.Not)
	}
	return f
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "") == s } // the page cannot send anything else

// A search in the database must find exactly what the live page lets through: in the fast table with its indexes, in the archive
// with other indexes, and in a table without any.
func TestSearchLikeLive(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("LOGD_TEST_SEED"); s != "" {
		seed, _ = strconv.ParseUint(s, 10, 64)
	}
	t.Log("LOGD_TEST_SEED =", seed)
	r := nasty{rand.New(rand.NewPCG(seed, 0))}
	base := time.Now().Truncate(24*time.Hour).UnixMilli() - 5*86400_000
	var evs []*event.Event
	for i := range 40000 {
		evs = append(evs, r.event(uint64(i+1), base+int64(i)*50+r.Int64N(1000)))
	}
	for part := range slices.Chunk(evs, 10000) {
		db.put(t, part)
	}
	for _, sql := range []string{"INSERT INTO " + db.Name + ".logs_archive SELECT * FROM " + db.Name + ".logs", "OPTIMIZE TABLE " + db.Name + ".logs FINAL"} {
		if err := db.Exec(ctx, sql, nil); err != nil {
			t.Fatal(err)
		}
	}
	rounds := 400
	if s := os.Getenv("LOGD_TEST_ROUNDS"); s != "" {
		rounds, _ = strconv.Atoi(s)
	}
	found, wrong := 0, 0
	for range rounds {
		f := r.filter(evs)
		var want []string
		for _, e := range evs {
			if f.Match(e) {
				want = append(want, strconv.FormatUint(e.ID, 10))
			}
		}
		if len(want) > 0 {
			found++
		}
		for _, x := range []table{{"logs", false, true}, {"logs_archive", true, true}, {"logs", true, true}} { // the last one is a table that does not have its indexes yet
			par := values{}
			c := db.cond(ctx, par, x)
			sql := "SELECT id FROM " + db.Name + "." + x.name + " WHERE 1" + c.where(&f) + " ORDER BY id"
			b, err := db.find(ctx, sql, par)
			if err != nil {
				t.Fatalf("%q (regex %v) not %q: %v\n%s\n%v", f.Text, f.Regex, f.Not, err, sql, par)
			}
			var got []string
			for _, l := range lines(b) {
				got = append(got, strings.Trim(string(l), "[]"))
			}
			if !slices.Equal(got, want) {
				wrong++
				only := func(a, b []string) (s string) {
					for _, id := range a {
						if !slices.Contains(b, id) {
							n, _ := strconv.Atoi(id)
							return fmt.Sprintf("%q (clock %d, head %d)", evs[n-1].Msg, evs[n-1].Clock, evs[n-1].Head)
						}
					}
					return "-"
				}
				t.Errorf("%q (regex %v) not %q in %+v: live %d, database %d\nonly live: %s\nonly database: %s\n%s\n%v", f.Text, f.Regex, f.Not, x, len(want), len(got), only(want, got), only(got, want), sql, par)
				if wrong > 5 {
					t.FailNow()
				}
			}
		}
	}
	t.Logf("%d filters, %d of them found something", rounds, found)
}

// The whole way: steps, bars, numbers of the applications, the first records and all pages after them.
func TestSearchSteps(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("LOGD_TEST_SEED"); s != "" {
		seed, _ = strconv.ParseUint(s, 10, 64)
	}
	t.Log("LOGD_TEST_SEED =", seed)
	r := nasty{rand.New(rand.NewPCG(seed, 1))}
	day := int64(86400_000)
	base := time.Now().Truncate(24*time.Hour).UnixMilli() - 6*day
	var evs []*event.Event
	for d := range int64(5) { // some hours every day, with many records at the same moment
		for range 8000 {
			ts := base + d*day + 9*3600_000 + r.Int64N(5)*3600_000 + r.Int64N(600)*100
			evs = append(evs, r.event(uint64(len(evs)+1), ts))
		}
	}
	for part := range slices.Chunk(evs, 8000) {
		db.put(t, part)
	}
	for d := range int64(2) { // the first two days are in the archive
		key := fmt.Sprintf("(1, toDateTime(%d, 'UTC'), 24)", (base+d*day)/1000)
		for _, sql := range []string{
			"INSERT INTO " + db.Name + ".logs_archive SELECT * FROM " + db.Name + ".logs WHERE part = toDateTime(" + strconv.FormatInt((base+d*day)/1000, 10) + ", 'UTC')",
			"ALTER TABLE " + db.Name + ".logs DROP PARTITION " + key,
		} {
			if err := db.Exec(ctx, sql, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	db.spanAt = time.Time{}
	loc := time.FixedZone("", 4*3600)
	rounds := 150
	if s := os.Getenv("LOGD_TEST_ROUNDS"); s != "" {
		rounds, _ = strconv.Atoi(s)
	}
	records := 0
	for round := range rounds {
		f := filter.Filter{}
		if r.IntN(3) > 0 {
			f = r.filter(evs)
		} else if r.IntN(2) == 0 {
			f.Faults = r.kinds()
			if r.IntN(3) == 0 {
				f.Host = "10.0.0.2"
			}
			if r.IntN(3) == 0 {
				f.Levels = 1 << (4 + r.IntN(2))
			}
			if r.IntN(3) == 0 {
				f.Facility = 1 + r.IntN(24)
			}
		}
		from := base + r.Int64N(5*day)
		to := from + 1 + int64(r.ExpFloat64()*float64([]int64{3600_000, day, 4 * day}[r.IntN(3)]))
		old := r.IntN(2) == 0
		var want []*event.Event
		for _, e := range evs {
			if e.TS >= from && e.TS < to && f.Match(e) {
				want = append(want, e)
			}
		}
		slices.SortFunc(want, func(a, b *event.Event) int {
			c := int(a.TS - b.TS)
			if c == 0 {
				c = int(a.ID) - int(b.ID)
			}
			if !old {
				c = -c
			}
			return c
		})
		what := fmt.Sprintf("round %d: %q (regex %v) not %q, %d..%d, old %v", round, f.Text, f.Regex, f.Not, from, to, old)
		n := 20 + r.IntN(200)
		s := &Search{DB: db, F: &f, From: from, To: to, Old: old, Rows: 100, Axis: NewAxis(from, to, n, loc)}
		bars, sources := make([]map[int]int64, len(s.Axis.Edges)-1), map[[2]string]int64{}
		var got []string
		stop := -1
		if r.IntN(3) == 0 {
			stop = r.IntN(6) // the browser stops and goes on later
		}
		at := s.start()
		var run func()
		run = func() {
			steps := 0
			err := s.Run(ctx, func(st *Step) error {
				if (old && st.From != at) || (!old && st.To != at) {
					t.Fatalf("%s: a step from %d to %d after %d", what, st.From, st.To, at)
				}
				if at = st.From; old {
					at = st.To
				}
				for k, v := range st.Bars {
					if bars[k[0]] == nil {
						bars[k[0]] = map[int]int64{}
					}
					bars[k[0]][k[1]] += v
				}
				for k, v := range st.Sources {
					sources[k] += v
				}
				for _, x := range st.Rows {
					id, _ := key(x)
					got = append(got, strconv.FormatInt(id, 10))
				}
				if steps++; steps-1 == stop && at != s.end() {
					return context.Canceled
				}
				return nil
			})
			if err == context.Canceled {
				stop = -1
				s.At, s.Rows = at, max(0, 100-len(got))
				run()
			} else if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
		run()
		if at != s.end() {
			t.Fatalf("%s: the search ended at %d", what, at)
		}
		total := 0
		for _, e := range want {
			i := s.Axis.bar(e.TS)
			if bars[i][int(e.Level)] == 0 {
				t.Fatalf("%s (levels %b, facility %d, sources %v, host %q): bar %d has too few records", what, f.Levels, f.Facility, f.Sources, f.Host, i)
			}
			bars[i][int(e.Level)]--
			sources[[2]string{e.Host, e.App}]--
			total++
		}
		for i, b := range bars {
			for l, n := range b {
				if n != 0 {
					t.Fatalf("%s: bar %d has %d records of level %d too many", what, i, n, l)
				}
			}
		}
		for k, n := range sources {
			if n != 0 {
				t.Fatalf("%s: %v has %d records too many", what, k, n)
			}
		}
		if len(got) < min(100, total) {
			t.Fatalf("%s: only %d first records of %d", what, len(got), total)
		}
		sums := make([]int, len(bars)) // now like the page: the bars tell how far the next records are
		for _, e := range want {
			sums[s.Axis.bar(e.TS)]++
		}
		for len(got) < total {
			i, d, seen := len(sums)-1, -1, 0
			if old {
				i, d = 0, 1
			}
			for ; ; i += d {
				if seen += sums[i]; seen >= len(got)+50 || i+d < 0 || i+d == len(sums) {
					break
				}
			}
			edge := max(s.Axis.Edges[i], from)
			if old {
				edge = min(s.Axis.Edges[i+1], to)
			}
			last := want[len(got)-1]
			rows, err := (&Search{DB: db, F: &f, From: from, To: to, Old: old}).After(ctx, last.TS, int64(last.ID), edge, 50)
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if len(rows) != min(50, total-len(got)) {
				t.Fatalf("%s: a page with %d records after %d of %d", what, len(rows), len(got), total)
			}
			for _, x := range rows {
				id, _ := key(x)
				got = append(got, strconv.FormatInt(id, 10))
			}
			if len(got) > 1500 {
				break
			}
		}
		for i, id := range got {
			if strconv.FormatUint(want[i].ID, 10) != id {
				t.Fatalf("%s: record %d is %s, want %d", what, i, id, want[i].ID)
			}
		}
		records += len(got)
	}
	t.Logf("%d searches, %d records", rounds, records)
}

// An export has every record exactly once, in all formats.
func TestExport(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	seed := uint64(time.Now().UnixNano())
	t.Log("seed", seed)
	r := nasty{rand.New(rand.NewPCG(seed, 2))}
	base := time.Now().Truncate(24*time.Hour).UnixMilli() - 3*86400_000
	var evs []*event.Event
	for i := range 30000 {
		e := r.event(uint64(i+1), base+r.Int64N(86400_000/100)*100)
		if r.IntN(20) == 0 {
			e.Msg = r.of([]string{"=", "+", "-", "@", "\t"}) + e.Msg[e.Head:]
			e.Head, e.Clock = 0, 0
		}
		evs = append(evs, e)
	}
	db.put(t, evs)
	if err := db.Exec(ctx, "INSERT INTO "+db.Name+".logs_archive SELECT * FROM "+db.Name+".logs WHERE ts < fromUnixTimestamp64Milli(toInt64("+strconv.FormatInt(base+20000_000, 10)+"))", nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(ctx, "ALTER TABLE "+db.Name+".logs DELETE WHERE ts < fromUnixTimestamp64Milli(toInt64("+strconv.FormatInt(base+20000_000, 10)+"))", map[string]string{"mutations_sync": "1"}); err != nil {
		t.Fatal(err)
	}
	db.spanAt = time.Time{}
	tbilisi, _ := time.LoadLocation("Asia/Tbilisi")
	names := map[string]string{"10.0.0.2": "app \"two\", სერვერი"}
	for round := range 24 {
		f := filter.Filter{}
		if round%2 == 0 {
			f = r.filter(evs)
		}
		x := Export{DB: db, F: &f, From: base + r.Int64N(40000_000), Format: []string{"log", "csv", "json"}[round/2%3], Prefix: round%4 == 1, Names: names, Loc: tbilisi}
		x.To = x.From + r.Int64N(86400_000)
		var want []*event.Event
		for _, e := range evs {
			if e.TS >= x.From && e.TS < x.To && f.Match(e) {
				want = append(want, e)
			}
		}
		slices.SortFunc(want, func(a, b *event.Event) int {
			if a.TS != b.TS {
				return int(a.TS - b.TS)
			}
			return int(a.ID) - int(b.ID)
		})
		var out bytes.Buffer
		if err := x.Run(ctx, &out); err != nil {
			t.Fatal(err)
		}
		name := func(e *event.Event) string {
			if n := names[e.Host]; n != "" {
				return n
			}
			return e.Host
		}
		row := func(e *event.Event, layout string) []string {
			return []string{time.UnixMilli(e.TS).In(tbilisi).Format(layout), name(e), e.Host, e.App, e.Level.String(), facilities[e.Facility], e.Logger, e.Msg}
		}
		switch x.Format {
		case "log":
			var b strings.Builder
			for _, e := range want {
				if x.Prefix {
					b.WriteString(name(e) + " " + e.App + " ")
				}
				b.WriteString(e.Msg + "\n")
			}
			if out.String() != b.String() {
				t.Fatalf("round %d: %d bytes, want %d", round, out.Len(), b.Len())
			}
		case "csv":
			s, ok := strings.CutPrefix(out.String(), "\ufeff")
			rows, err := csv.NewReader(strings.NewReader(s)).ReadAll()
			if err != nil || !ok || len(rows) != len(want)+1 || !slices.Equal(rows[0], exported) {
				t.Fatalf("round %d: %d rows, want %d: %v", round, len(rows), len(want), err)
			}
			for i, e := range want {
				w := row(e, "2006-01-02 15:04:05.000")
				if strings.ContainsAny(e.Msg[:1], "=+-@\t\r") {
					w[7] = "'" + w[7]
				}
				if !slices.Equal(rows[i+1], w) {
					t.Fatalf("round %d:\n%q\n%q", round, rows[i+1], w)
				}
			}
		case "json":
			d := json.NewDecoder(&out)
			for _, e := range want {
				var got map[string]string
				if err := d.Decode(&got); err != nil {
					t.Fatal(err)
				}
				for i, w := range row(e, "2006-01-02T15:04:05.000-07:00") {
					if got[exported[i]] != strings.ToValidUTF8(w, "\ufffd") {
						t.Fatalf("round %d: %s is %q, want %q", round, exported[i], got[exported[i]], w)
					}
				}
			}
			if d.More() {
				t.Fatal("too much")
			}
		}
		if round < 6 {
			t.Logf("%s: %d records", x.Format, len(want))
		}
	}
}

// The lines around a record are the ones that arrived right before and after it.
func TestNear(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	r := nasty{rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 3))}
	base := time.Now().UnixMilli() - 3600_000
	var evs []*event.Event
	at := base
	for i := range 20000 {
		if at += r.Int64N(100); r.IntN(2000) == 0 {
			at += 40 * 60_000 // a long break
		}
		e := r.event(uint64(i+1), at-r.Int64N(3000)) // the times are not exactly in order
		evs = append(evs, e)
	}
	db.put(t, evs[:10000])
	if err := db.Exec(ctx, "INSERT INTO "+db.Name+".logs_archive SELECT * FROM "+db.Name+".logs", nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(ctx, "TRUNCATE TABLE "+db.Name+".logs", nil); err != nil {
		t.Fatal(err)
	}
	db.put(t, evs[10000:])
	db.spanAt = time.Time{}
	for range 200 {
		e := evs[r.IntN(len(evs))]
		f := filter.Filter{Host: e.Host}
		if r.IntN(2) == 0 {
			f = filter.Filter{Sources: map[[2]string]bool{{e.Host, e.App}: true}}
		}
		after, n := r.IntN(2) == 0, 1+r.IntN(300)
		var want []string
		for i := range evs {
			x := evs[i]
			if !after {
				x = evs[len(evs)-1-i]
			}
			if len(want) < n && f.Match(x) && (after && x.ID > e.ID || !after && x.ID < e.ID) {
				want = append(want, strconv.FormatUint(x.ID, 10))
			}
		}
		rows, err := db.Near(ctx, &f, e.ID, e.TS, after, n)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, x := range rows {
			id, _ := key(x)
			got = append(got, strconv.FormatInt(id, 10))
		}
		if !slices.Equal(got, want) {
			t.Fatalf("around %d, after %v, %d: got %d, want %d\n%v\n%v", e.ID, after, n, len(got), len(want), got, want)
		}
	}
}

// Lists may be long and have every character.
func TestLists(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	r := nasty{rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 5))}
	for _, n := range []int{0, 1, 3, 500, 4000} {
		list, pairs := []string{}, [][2]string{}
		want := ""
		for range n {
			s := r.text(3)
			list, pairs = append(list, s), append(pairs, [2]string{s, "it's \\ \t " + s})
			want += s
		}
		for i := range 2 {
			par := values{}
			sql := "SELECT hex(sipHash64(arrayStringConcat(" + par.list(list) + "))), length(" + par.list(list[:min(n, 5)]) + ")"
			if i == 1 {
				sql = "SELECT hex(sipHash64(arrayStringConcat(arrayMap(x -> x.1, " + par.pairs(pairs) + ")))), countEqual(arrayMap(x -> x.2 = concat('it\\'s \\\\ \\t ', x.1), " + par.pairs(pairs) + "), 0)"
			}
			got, err := db.Rows(ctx, sql, par)
			if err != nil {
				t.Fatalf("%d: %v", n, err)
			}
			w, err := db.Rows(ctx, "SELECT hex(sipHash64({w:String}))", map[string]string{"w": want[:min(len(want), 30000)]})
			if err != nil {
				t.Fatal(err)
			}
			if len(want) <= 30000 && got[0][0] != w[0][0] || i == 1 && got[0][1] != "0" || i == 0 && got[0][1] != strconv.Itoa(min(n, 5)) {
				t.Errorf("%d, %d: %v, want %v", n, i, got, w)
			}
		}
	}
}
