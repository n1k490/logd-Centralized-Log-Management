package store

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"logd/internal/filter"
)

// Search is one look into the stored logs: a filter over a span of time.
//
// It goes through the time step by step, the newest logs first, and reports after every step. So the first results are there
// at once, even if the whole search takes minutes, and it can be stopped at any moment.
type Search struct {
	DB       *DB
	F        *filter.Filter
	From, To int64 // unix ms, To is not included
	Axis     Axis
	Old      bool  // the oldest first
	Rows     int   // records to return at least, if there are so many; the rest is only counted
	At       int64 // go on from here, 0: from the beginning
}

// Step is what one step has brought.
type Step struct {
	From, To int64
	Bars     map[[2]int]int64    // bar, level: records
	Sources  map[[2]string]int64 // host, application: records
	Rows     [][]byte            // JSON lists as in live.AppendEvent, in the order of the search
	Done     float64             // so much of the whole search is done, 0 to 1
}

const (
	five      = 5 * 60 * 1000          // ms; the tables are sorted in pieces of 5 minutes
	firstLook = 1 << 20                // records that the first step looks at
	goodStep  = 400 * time.Millisecond // a step should take about this long
	fewRows   = 2000                   // so many records are read at once instead of being counted first
)

// columns of a record as the page expects them
const recordSQL = `id, toUnixTimestamp64Milli(ts), host, app, CAST(level, 'Int8'), facility, logger, body, line, toUnixTimestamp64Milli(recv), if(fault = 0, '', leftPad(lower(hex(fault)), 16, '0'))`

/* ---------- time ---------- */

// Axis divides the time into the bars of the chart.
type Axis struct {
	Edges []int64 // unix ms, one more than bars
	unit  int64   // counting in the database is done in pieces of this size
}

var steps = []time.Duration{
	time.Millisecond, 2 * time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond,
	time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second, 30 * time.Second,
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour,
}

// NewAxis finds round bars, at most n. Bars of a day or more follow the calendar.
func NewAxis(from, to int64, n int, loc *time.Location) Axis {
	start := time.UnixMilli(from).In(loc)
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, loc)
	for _, s := range steps {
		ms := s.Milliseconds()
		first := day.UnixMilli() + (from-day.UnixMilli())/ms*ms
		if (to-first+ms-1)/ms > int64(n) {
			continue
		}
		a := Axis{unit: ms}
		for e := first; ; e += ms {
			a.Edges = append(a.Edges, e)
			if e >= to {
				return a
			}
		}
	}
	for days := 1; ; days = map[int]int{1: 2, 2: 7, 7: 14, 14: 30}[days] {
		a := Axis{unit: 15 * 60 * 1000}
		for d := day; ; d = time.Date(d.Year(), d.Month(), d.Day()+days, 0, 0, 0, 0, loc) {
			a.Edges = append(a.Edges, d.UnixMilli())
			if d.UnixMilli() >= to {
				break
			}
		}
		if len(a.Edges)-1 <= n || days == 30 {
			return a
		}
	}
}

func (a Axis) bar(ms int64) int {
	i, exact := slices.BinarySearch(a.Edges, ms)
	if !exact {
		i--
	}
	return min(max(i, 0), len(a.Edges)-2)
}

func between(from, to int64) string {
	return fmt.Sprintf("ts >= fromUnixTimestamp64Milli(toInt64(%d), 'UTC') AND ts < fromUnixTimestamp64Milli(toInt64(%d), 'UTC')", from, to)
}

/* ---------- where the logs are ---------- */

// Span is the time of the logs in one table, in pieces of 5 minutes. It is empty if To is 0.
type Span struct{ From, To int64 }

func (s Span) touches(from, to int64) bool { return s.To > from && s.From < to }

// Spans tells what the tables hold. The answer comes from the primary index, so it costs almost nothing.
func (d *DB) Spans(ctx context.Context) (hot, archive Span, err error) {
	d.spanMu.Lock()
	defer d.spanMu.Unlock()
	if time.Since(d.spanAt) < 5*time.Second {
		return d.spans[0], d.spans[1], nil
	}
	one := func(i int, table string) string {
		return fmt.Sprintf("SELECT %d, count(), toUnixTimestamp(min(toStartOfFiveMinutes(ts))), toUnixTimestamp(max(toStartOfFiveMinutes(ts))) FROM %s.%s", i, d.Name, table)
	}
	rows, err := d.Rows(ctx, one(0, "logs")+" UNION ALL "+one(1, "logs_archive"), nil)
	if err != nil {
		return hot, archive, err
	}
	var s [2]Span
	for _, r := range rows {
		n, _ := strconv.ParseInt(r[1], 10, 64)
		from, _ := strconv.ParseInt(r[2], 10, 64)
		to, _ := strconv.ParseInt(r[3], 10, 64)
		if n > 0 {
			s[r[0][0]-'0'] = Span{from * 1000, to*1000 + five}
		}
	}
	d.spans, d.spanAt = s, time.Now()
	return s[0], s[1], nil
}

type spanCache struct {
	spanMu sync.Mutex
	spans  [2]Span
	spanAt time.Time
	parts  map[string]known // words by a part of them

	moves atomic.Int64 // odd while logs change from one table to the other
}

// change runs a step that moves logs from one table to the other. For a moment they are in both, and a search must not count them twice.
func (d *DB) change(f func() error) error {
	d.moves.Add(1)
	defer func() {
		d.spanMu.Lock()
		d.spanAt = time.Time{}
		d.spanMu.Unlock()
		d.moves.Add(1)
	}()
	return f()
}

// steady repeats a question to both tables if logs have changed the table meanwhile.
func (d *DB) steady(ctx context.Context, f func() error) error {
	for {
		n := d.moves.Load()
		if n%2 == 0 {
			if err := f(); err != nil || d.moves.Load() == n {
				return err
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

type table struct {
	name    string
	archive bool
	young   bool // the logs are still arriving
}

// tables names the tables that may have logs of this time.
func (d *DB) tables(ctx context.Context, from, to int64) (out []table, err error) {
	hot, archive, err := d.Spans(ctx)
	young := to > time.Now().UnixMilli()-2*five
	if hot.touches(from, to) || to > hot.To { // new logs arrive all the time
		out = append(out, table{d.Name + ".logs", false, young})
	}
	if archive.touches(from, to) {
		out = append(out, table{d.Name + ".logs_archive", true, young})
	}
	return out, err
}

/* ---------- the way through the time ---------- */

// piece is a time of 5 minutes that has logs.
type piece struct{ at, n int64 }

// pieces tells where there are logs that the filter lets through, as far as this can be said without their text, and how many have
// to be looked at there. The table of numbers knows that. So a search jumps over times without logs, and every step gets about the
// same work.
func (s *Search) pieces(ctx context.Context) ([]piece, error) {
	par := values{}
	c := cond{par: par}
	set := s.DB.searching()
	set["default_format"] = "TabSeparated"
	having := ""
	if m := c.marks(s.F); len(m) > 0 { // logs of other levels stand between the wanted ones, so they cost time too
		having = " HAVING sum(if(" + strings.Join(m, " AND ") + ", n, 0)) > 0"
	}
	span := fmt.Sprintf("minute >= toDateTime(%d, 'UTC') AND minute < toDateTime(%d, 'UTC')", s.From/five*five/1000, (s.To+minute-1)/minute*minute/1000)
	where := join(c.sources(s.F))
	if len(s.F.Faults) > 0 { // most errors come only now and then
		where += fmt.Sprintf(" AND toStartOfFiveMinutes(minute) IN (SELECT toStartOfFiveMinutes(minute) FROM %s.faults WHERE %s%s)", s.DB.Name, span, join(slices.Concat(c.sources(s.F), c.kind(s.F))))
	}
	b, err := s.DB.read(ctx, fmt.Sprintf(`SELECT toUnixTimestamp(toStartOfFiveMinutes(minute)) AS p, sum(n) FROM %s.counts WHERE %s%s GROUP BY p%s ORDER BY p`, s.DB.Name, span, where, having), par, set)
	if err != nil {
		return nil, err
	}
	var out []piece
	for _, l := range lines(b) {
		at, n, ok := strings.Cut(string(l), "\t")
		sec, e1 := strconv.ParseInt(at, 10, 64)
		num, e2 := strconv.ParseInt(n, 10, 64)
		if !ok || e1 != nil || e2 != nil {
			return nil, fmt.Errorf("unexpected answer of the database: %.100s", l)
		}
		out = append(out, piece{sec * 1000, max(1, num)})
	}
	return s.fresh(out, time.Now().UnixMilli()), nil
}

// fresh adds the last minutes. What has just arrived may not be in the numbers yet.
func (s *Search) fresh(l []piece, now int64) []piece {
	for at := (now - 2*five) / five * five; at <= now; at += five {
		if at+five <= s.From || at >= s.To {
			continue
		}
		if i, ok := slices.BinarySearchFunc(l, at, func(p piece, at int64) int { return cmp.Compare(p.at, at) }); !ok {
			l = slices.Insert(l, i, piece{at, 1})
		}
	}
	return l
}

// leg is the next part of the way.
type leg struct {
	From, To int64 // the whole time of it, also without logs
	lo, hi   int64 // where the logs are
	n        int64 // about so many have to be looked at
}

// next returns the part that follows after a moment. It has at most want records to look at, but at least one second of logs.
// It does not go over the border, where the archive begins and everything takes longer.
func (s *Search) next(l []piece, at, want, border int64) leg {
	g := leg{From: s.From, To: at}
	i, _ := slices.BinarySearchFunc(l, at, func(p piece, at int64) int { return cmp.Compare(p.at, at) })
	d := -1
	if i--; s.Old {
		g, i, d = leg{From: at, To: s.To}, max(0, i), 1
	}
	for ; i >= 0 && i < len(l); i += d {
		p := l[i]
		from, to := max(p.at, g.From), min(p.at+five, g.To)
		if from >= to {
			continue
		}
		n, more := max(1, p.n*(to-from)/five), true
		switch {
		case g.n > 0 && (g.n+n > want || !s.Old && g.hi > border && from < border):
			// belongs to the next part
		case g.n == 0 && n > 2*want && to-from > 1000: // very many logs in a short time
			size := max(1000, (to-from)*want/n)
			if g.lo, g.hi = from, min(to, from+size); !s.Old {
				g.lo, g.hi = max(from, to-size), to
			}
			g.n = max(1, n*(g.hi-g.lo)/(to-from))
		default:
			if g.n == 0 {
				g.lo, g.hi = from, to
			}
			g.lo, g.hi = min(g.lo, from), max(g.hi, to)
			g.n += n
			more = false
		}
		if more {
			if g.From = g.lo; s.Old {
				g.From, g.To = at, g.hi
			}
			return g
		}
	}
	return g // to the end
}

/* ---------- queries ---------- */

const manyWords = 1000

// cond prepares the conditions for one table.
func (d *DB) cond(ctx context.Context, par values, t table) cond {
	l := d.layout.Load()
	c := cond{par: par, archive: t.archive || l == nil || !l.hot, reads: new(bool)}
	age := time.Minute
	if t.young { // new words arrive too
		age = time.Second
	}
	c.words = func(part string) ([]string, bool) {
		d.spanMu.Lock()
		k, ok := d.parts[part]
		d.spanMu.Unlock()
		if ok && time.Since(k.at) < age {
			return k.words, len(k.words) <= manyWords
		}
		set := d.searching()
		set["default_format"] = "TabSeparated"
		b, err := d.read(ctx, "SELECT DISTINCT hex(token) FROM mergeTreeTextIndex("+d.Name+", logs, names) WHERE position(token, {part:String}) > 0 LIMIT "+strconv.Itoa(manyWords+1), map[string]string{"part": part}, set)
		if err != nil {
			return nil, false
		}
		var out []string
		for _, l := range lines(b) {
			w, err := hex.DecodeString(string(l)) // it may have broken characters
			if err != nil {
				return nil, false
			}
			out = append(out, string(w))
		}
		d.spanMu.Lock()
		if len(d.parts) > 200 || d.parts == nil {
			d.parts = map[string]known{}
		}
		d.parts[part] = known{time.Now(), out}
		d.spanMu.Unlock()
		return out, len(out) <= manyWords
	}
	return c
}

type known struct {
	at    time.Time
	words []string
}

// searching are the settings of every query that people start. They must not get in the way of new logs.
func (d *DB) searching() map[string]string {
	set := map[string]string{
		"readonly": "2", "cancel_http_readonly_queries_on_client_close": "1", // a search that nobody waits for any more stops
		"max_threads":                 strconv.Itoa(max(1, runtime.NumCPU()-1)),
		"os_threads_nice_value_query": "10",
		// words by a part of them, however many there are
		"text_index_like_min_pattern_length": "1", "text_index_like_max_postings_to_read": "1000000",
		"optimize_or_like_chain": "0", // four alternatives or more would become one function that does not use the index
	}
	if l := d.layout.Load(); l == nil || !l.hot { // indexes that only some pieces have would make it slower
		set["use_skip_indexes"], set["query_plan_direct_read_from_text_index"] = "0", "0"
	}
	return set
}

func (d *DB) find(ctx context.Context, sql string, par values) ([]byte, error) {
	set := d.searching()
	set["default_format"], set["wait_end_of_query"] = "JSONCompactEachRow", "1"
	set["output_format_json_quote_64bit_integers"], set["output_format_json_escape_forward_slashes"], set["output_format_json_validate_utf8"] = "0", "0", "1"
	return d.read(ctx, sql, par, set)
}

func lines(b []byte) [][]byte {
	if len(b) == 0 {
		return nil
	}
	return bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n"))
}

// records returns up to n records of a time: ordered by time or only by id, down or up.
func (d *DB) records(ctx context.Context, f *filter.Filter, from, to int64, more string, byTime, up bool, n int) ([][]byte, error) {
	order := map[bool]string{true: "ts, id", false: "id"}[byTime]
	if !up {
		order = strings.ReplaceAll(order+",", ",", " DESC,")
		order = strings.TrimSuffix(order, ",")
	}
	var out [][]byte
	return out, d.steady(ctx, func() error {
		out = nil
		tables, err := d.tables(ctx, from, to)
		for _, t := range tables {
			if err != nil {
				break
			}
			par := values{}
			var b []byte
			b, err = d.find(ctx, "SELECT "+recordSQL+" FROM "+t.name+" WHERE "+between(from, to)+more+d.cond(ctx, par, t).where(f)+" ORDER BY "+order+" LIMIT "+strconv.Itoa(n), par)
			out = merge(out, lines(b), byTime, up, n)
		}
		return err
	})
}

// key reads id and time from the start of a record.
func key(r []byte) (id, ts int64) {
	i := bytes.IndexByte(r, ',')
	j := i + 1 + bytes.IndexByte(r[i+1:], ',')
	id, _ = strconv.ParseInt(string(bytes.TrimSpace(r[1:i])), 10, 64)
	ts, _ = strconv.ParseInt(string(bytes.TrimSpace(r[i+1:j])), 10, 64)
	return id, ts
}

// merge puts the records of both tables into one order: by time or only by id, down or up.
func merge(a, b [][]byte, byTime, up bool, n int) [][]byte {
	if len(a) == 0 || len(b) == 0 {
		return append(a, b...)
	}
	out := append(slices.Clone(a), b...)
	slices.SortStableFunc(out, func(x, y []byte) int {
		i1, t1 := key(x)
		i2, t2 := key(y)
		c := cmp.Compare(i1, i2)
		if byTime {
			c = cmp.Or(cmp.Compare(t1, t2), c)
		}
		if !up {
			c = -c
		}
		return c
	})
	return out[:min(n, len(out))]
}

// count fills the bars and the numbers of the applications of a step with what is found in a time.
func (s *Search) count(ctx context.Context, st *Step, from, to int64) (total int64, err error) {
	var b []byte
	err = s.DB.steady(ctx, func() error {
		par, all := values{}, []string{}
		tables, err := s.DB.tables(ctx, from, to)
		for _, t := range tables {
			all = append(all, fmt.Sprintf(`SELECT grouping(host), u, l, host, app, count() FROM (
				SELECT intDiv(toUnixTimestamp64Milli(ts) - %d, %d) AS u, CAST(level, 'Int8') AS l, host, app FROM %s WHERE %s%s
				) GROUP BY GROUPING SETS ((u, l), (host, app))`, s.Axis.Edges[0], s.Axis.unit, t.name, between(from, to), s.DB.cond(ctx, par, t).where(s.F)))
		}
		if err == nil && len(all) > 0 {
			b, err = s.DB.find(ctx, strings.Join(all, " UNION ALL "), par)
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	return s.sum(st, b)
}

// sum adds the answer to a question of count.
func (s *Search) sum(st *Step, b []byte) (total int64, err error) {
	for _, l := range lines(b) {
		var set, level int
		var unit, n int64
		var host, app string
		if err := json.Unmarshal(l, &[]any{&set, &unit, &level, &host, &app, &n}); err != nil {
			return 0, fmt.Errorf("unexpected answer of the database: %.100s", l)
		}
		if set == 0 {
			st.Sources[[2]string{host, app}] += n
			continue
		}
		st.Bars[[2]int{s.Axis.bar(s.Axis.Edges[0] + unit*s.Axis.unit), level}] += n
		total += n
	}
	return total, nil
}

const minute = 60 * 1000

// countAll counts without looking at the logs: the database adds up the numbers of every minute when it stores new logs.
// Only the incomplete minutes at both ends are counted the usual way.
func (s *Search) countAll(ctx context.Context, x numbers) (*Step, int64, error) {
	st := &Step{From: s.From, To: s.To, Bars: map[[2]int]int64{}, Sources: map[[2]string]int64{}, Done: 1}
	from, to := (s.From+minute-1)/minute*minute, s.To/minute*minute
	par := values{}
	b, err := s.DB.find(ctx, fmt.Sprintf(`SELECT grouping(host), u, l, host, app, sum(n) FROM (
		SELECT intDiv(toUnixTimestamp(minute) * 1000 - %d, %d) AS u, CAST(level, 'Int8') AS l, host, app, n FROM %s.%s WHERE minute >= toDateTime(%d, 'UTC') AND minute < toDateTime(%d, 'UTC')%s
		) GROUP BY GROUPING SETS ((u, l), (host, app))`, s.Axis.Edges[0], s.Axis.unit, s.DB.Name, x.name, from/1000, to/1000, join(cond{par: par}.simple(s.F))), par)
	if err != nil {
		return nil, 0, err
	}
	total, err := s.sum(st, b)
	for _, end := range [][2]int64{{s.From, from}, {to, s.To}} {
		if err != nil || end[0] == end[1] {
			continue
		}
		n := int64(0)
		n, err = s.count(ctx, st, end[0], end[1])
		total += n
	}
	return st, total, err
}

// take counts records that were read completely.
func (s *Search) take(st *Step, rows [][]byte) error {
	for _, r := range rows {
		var id, ts int64
		var host, app string
		var level int
		if err := json.Unmarshal(r, &[]any{&id, &ts, &host, &app, &level}); err != nil {
			return fmt.Errorf("unexpected answer of the database: %.100s", r)
		}
		st.Bars[[2]int{s.Axis.bar(ts), level}]++
		st.Sources[[2]string{host, app}]++
	}
	return nil
}

/* ---------- the search ---------- */

// Run goes through the time and calls report after every step. An error of report ends the search.
func (s *Search) Run(ctx context.Context, report func(*Step) error) error {
	l, err := s.pieces(ctx)
	if err != nil {
		return err
	}
	if x, ok := numbersFor(s.F); ok && s.At == 0 && s.Axis.unit%minute == 0 && s.Axis.Edges[0]%minute == 0 && s.To-s.From > 2*minute {
		st, total, err := s.countAll(ctx, x)
		if err == nil && total > 0 && s.Rows > 0 {
			st.Rows, err = s.page(ctx, l, int64(s.Rows), s.Rows, "")
		}
		if err != nil {
			return err
		}
		return report(st)
	}
	_, archive, err := s.DB.Spans(ctx)
	if err != nil {
		return err
	}
	all, done := int64(0), int64(0)
	for _, p := range l {
		all += max(1, p.n*(min(p.at+five, s.To)-max(p.at, s.From))/five)
	}
	want, share, have, deep := int64(firstLook), -1.0, 0, false
	var speed pace
	at := s.start()
	if s.At > s.From && s.At < s.To {
		at = s.At
	}
	for at != s.end() {
		g := s.next(l, at, want, archive.To)
		if !s.Old && !deep && g.n > 0 && g.hi <= archive.To {
			deep, want, speed = true, firstLook, pace{} // in the archive everything takes longer
			g = s.next(l, at, want, archive.To)
		}
		st := &Step{From: g.From, To: g.To, Bars: map[[2]int]int64{}, Sources: map[[2]string]int64{}}
		if g.n > 0 {
			total, took, err := s.look(ctx, st, l, g, share, s.Rows-have)
			if err != nil {
				return err
			}
			have += len(st.Rows)
			done += g.n
			share = float64(total) / float64(g.n)
			want = speed.next(g.n, took)
		}
		if at = g.From; s.Old {
			at = g.To
		}
		st.Done = min(1, float64(done)/float64(max(1, all)))
		if err := report(st); err != nil {
			return err
		}
	}
	return nil
}

// pace finds the size of the next step. A question to the database takes some time for every record, and some time whatever its size,
// because the indexes belong to large pieces of a table. How much of both, that is what the steps so far tell; the last ones count most.
type pace struct {
	w, n, t, nn, nt float64 // sums
	fixed           float64 // seconds
	known           bool
}

func (p *pace) next(n int64, took time.Duration) int64 {
	const keep = 0.6
	x, y, good := float64(n), took.Seconds(), goodStep.Seconds()
	p.w, p.n, p.t, p.nn, p.nt = p.w*keep+1, p.n*keep+x, p.t*keep+y, p.nn*keep+x*x, p.nt*keep+x*y
	if d := p.w*p.nn - p.n*p.n; d > 0.01*p.w*p.nn { // there were steps of different sizes
		each := (p.w*p.nt - p.n*p.t) / d
		p.fixed, p.known = min(max(0, (p.t-each*p.n)/p.w), 0.95*p.t/p.w), true
	}
	size := x * min(8, max(2, good/y)) // one that is larger, to see what happens
	switch each := (p.t/p.w - p.fixed) / (p.n / p.w); {
	case p.known:
		size = max(good-p.fixed, good/2, p.fixed) / each // at least half of the time is for the records
	case y > 10*good:
		size = x / 2
	}
	return max(firstLook/8, int64(min(8*x, max(x/4, size))))
}

// look counts what is found in one part of the way, and reads the first records if there are still some to show.
// share tells how many of the records were found before that, it is negative if nothing is known. took is the time for looking,
// without that for the records.
func (s *Search) look(ctx context.Context, st *Step, l []piece, g leg, share float64, rows int) (total int64, took time.Duration, err error) {
	began := time.Now()
	if rows > 0 && share*float64(g.n) < fewRows/2 && !s.light(ctx, g) {
		// probably only a few, so they are read at once: that is only one way through the text
		if st.Rows, err = s.DB.records(ctx, s.F, g.lo, g.hi, "", true, s.Old, fewRows+1); err != nil {
			return 0, 0, err
		}
		if took = time.Since(began); len(st.Rows) <= fewRows {
			return int64(len(st.Rows)), took, s.take(st, st.Rows)
		}
		st.Rows = st.Rows[:min(rows, fewRows)]
		total, err = s.count(ctx, st, g.lo, g.hi)
		return total, took, err
	}
	total, err = s.count(ctx, st, g.lo, g.hi)
	if took = time.Since(began); err == nil && total > 0 && rows > 0 {
		part := Search{DB: s.DB, F: s.F, From: g.lo, To: g.hi, Old: s.Old}
		st.Rows, err = part.page(ctx, l, 2*int64(rows)*g.n/total, rows, "")
	}
	return total, took, err
}

// light tells whether counting does not need the text, because the indexes know the answer. Then it costs much less than reading records.
func (s *Search) light(ctx context.Context, g leg) bool {
	tables, err := s.DB.tables(ctx, g.lo, g.hi)
	for _, t := range tables {
		if c := s.DB.cond(ctx, values{}, t); err == nil {
			if c.where(s.F); *c.reads {
				return false
			}
		}
	}
	return err == nil
}

func (s *Search) start() int64 {
	if s.Old {
		return s.From
	}
	return s.To
}

func (s *Search) end() int64 {
	if s.Old {
		return s.To
	}
	return s.From
}

// page reads up to n records from the beginning of the time. Probably it is enough to look at the first want ones.
func (s *Search) page(ctx context.Context, l []piece, want int64, n int, more string) (out [][]byte, err error) {
	for at := s.start(); at != s.end() && len(out) < n; want *= 8 {
		g := s.next(l, at, max(want, firstLook/8), 0)
		if g.n > 0 {
			rows, err := s.DB.records(ctx, s.F, g.lo, g.hi, more, true, s.Old, n-len(out))
			if err != nil {
				return out, err
			}
			out = append(out, rows...)
		}
		if at = g.From; s.Old {
			at = g.To
		}
	}
	return out, nil
}

// After returns up to n records that follow a given one in the order of the search. Up to the time edge there should be so many.
func (s *Search) After(ctx context.Context, ts, id, edge int64, n int) (out [][]byte, err error) {
	near, sign := Search{DB: s.DB, F: s.F, From: s.From, To: min(s.To, ts+1)}, "<"
	if s.Old {
		near, sign = Search{DB: s.DB, F: s.F, From: max(s.From, ts), To: s.To, Old: true}, ">"
	}
	far := near
	if edge > near.From && edge < near.To {
		if near.From, far.To = edge, edge; s.Old {
			near.From, near.To, far.From, far.To = far.From, edge, edge, s.To
		}
	} else {
		far.From = far.To
	}
	more := fmt.Sprintf(" AND (toUnixTimestamp64Milli(ts), id) %s (%d, %d)", sign, ts, id)
	for _, x := range []Search{near, far} {
		if x.From >= x.To || len(out) >= n {
			continue
		}
		l, err := x.pieces(ctx)
		if err != nil {
			return out, err
		}
		rows, err := x.page(ctx, l, firstLook, n-len(out), more)
		if err != nil {
			return out, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// Newest returns the time of the newest log if it is later than the given one, otherwise 0.
func (d *DB) Newest(ctx context.Context, after int64) (int64, error) {
	r, err := d.Rows(ctx, "SELECT toUnixTimestamp64Milli(max(ts)) FROM "+d.Name+".logs WHERE "+between(after, after+24*3600*1000), nil)
	if err != nil || len(r) != 1 {
		return 0, err
	}
	return strconv.ParseInt(r[0][0], 10, 64)
}

// Near returns up to n records from one side of a record, the closest first. They come in the order of their arrival,
// which is also their order in the log file. It looks at the closest minutes first and goes further only if that is not enough.
func (d *DB) Near(ctx context.Context, f *filter.Filter, id uint64, ts int64, after bool, n int) (out [][]byte, err error) {
	const slack = 15 * 60 * 1000 // lines do not arrive exactly in the order of their times
	for _, reach := range []time.Duration{5 * time.Minute, time.Hour, 12 * time.Hour, 5 * 24 * time.Hour, 60 * 24 * time.Hour} {
		from, to, side := ts-reach.Milliseconds(), ts+slack, " AND id < "
		if after {
			from, to, side = ts-slack, ts+reach.Milliseconds(), " AND id > "
		}
		rows, err := d.records(ctx, f, from, to, side+strconv.FormatUint(id, 10), false, after, n)
		if err != nil {
			return out, err // what was found nearby is still useful
		}
		if out = rows; len(out) >= n {
			break
		}
	}
	return out, nil
}
