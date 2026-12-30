package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"logd/internal/event"
	"logd/internal/filter"
)

// Everything that the pages and the alerts read from the numbers of the errors must be what is in the logs.
func TestFaults(t *testing.T) {
	db, ctx := testDB(t), context.Background()
	r := nasty{rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 1))}
	now := time.Now().UnixMilli()
	base := now - 9*86400_000
	var evs []*event.Event
	for i := range 6000 {
		at := base + r.Int64N(now-base)
		if i%3 == 0 { // many in a short time
			at = base + 3*86400_000 + r.Int64N(3600_000)
		}
		evs = append(evs, r.event(uint64(i+1), at))
	}
	for part := range slices.Chunk(evs, 1000) {
		db.put(t, part)
	}

	hosts, apps := []string{"", "10.0.0.1", "10.0.0.2"}, []string{"", "jboss", "nginx", "it's"}
	quiets := func() (out []Quiet) {
		for range r.IntN(4) {
			q := Quiet{Host: r.of(hosts), App: r.of(apps)}
			if r.IntN(3) > 0 || q.Host == "" && q.App == "" {
				q.Faults = slices.Collect(maps.Keys(r.kinds()))
			}
			out = append(out, q)
		}
		return out
	}
	silent := func(l []Quiet, e *event.Event) bool {
		return slices.ContainsFunc(l, func(q Quiet) bool {
			return (q.Host == "" || q.Host == e.Host) && (q.App == "" || q.App == e.App) && (len(q.Faults) == 0 || slices.Contains(q.Faults, e.Fault))
		})
	}
	for round := range 120 {
		var f filter.Filter
		if r.IntN(3) == 0 {
			f.Sources = map[[2]string]bool{{"10.0.0.1", "jboss"}: true, {"10.0.0.2", "it's"}: true}
		}
		if r.IntN(3) == 0 {
			f.Faults = r.kinds()
		}
		if r.IntN(4) == 0 {
			f.Levels = 1 << event.Fatal
		}
		if err := f.Prepare(); err != nil {
			t.Fatal(err)
		}
		quiet := quiets()
		from := base + r.Int64N(now-base)
		to := from + 1 + r.Int64N([]int64{600_000, 86400_000, 9 * 86400_000}[r.IntN(3)])
		a := NewAxis(from, to, 30+r.IntN(100), tb)
		first, last := from/minute*minute, (to+minute-1)/minute*minute // whole minutes

		type key struct {
			fault     uint64
			host, app string
		}
		rows, bars := map[key]*FaultRow{}, map[uint64]map[int]int64{}
		for _, e := range evs {
			if e.Fault == 0 || e.TS < first || e.TS >= last || !f.Match(e) || silent(quiet, e) {
				continue
			}
			k, m := key{e.Fault, e.Host, e.App}, e.TS/minute*minute
			if rows[k] == nil {
				rows[k] = &FaultRow{Fault: e.Fault, Host: e.Host, App: e.App, First: m, Last: m}
			}
			x := rows[k]
			x.N, x.First, x.Last = x.N+1, min(x.First, m), max(x.Last, m)
			if bars[e.Fault] == nil {
				bars[e.Fault] = map[int]int64{}
			}
			bars[e.Fault][a.bar(m/max(minute, min(15*minute, a.unit))*max(minute, min(15*minute, a.unit)))]++
		}
		got, err := db.Faults(ctx, &f, from, to, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(rows) {
			t.Fatalf("round %d: %d rows instead of %d", round, len(got), len(rows))
		}
		for _, x := range got {
			if w := rows[key{x.Fault, x.Host, x.App}]; w == nil || *w != x {
				t.Fatalf("round %d: %+v instead of %+v", round, x, w)
			}
		}
		if g, err := db.FaultBars(ctx, &f, a, from, to, quiet); err != nil || !reflect.DeepEqual(g, bars) {
			t.Fatalf("round %d: %v\n%v\n%v", round, err, g, bars)
		}

		// what is usual: before the moment since every ERROR counts, after it only those with a number
		start, since := time.UnixMilli(from).Truncate(time.Minute), time.UnixMilli(base+r.Int64N(now-base)).Truncate(time.Minute)
		type win struct {
			host, app string
			at        int64
		}
		want := map[win]int{}
		for _, e := range evs {
			if e.TS >= start.UnixMilli() && (e.TS < since.UnixMilli() && e.Level >= event.Error || e.TS >= since.UnixMilli() && e.Fault != 0 && !silent(quiet, e)) {
				want[win{e.Host, e.App, e.TS / 300_000 * 300}]++
			}
		}
		l, err := db.ErrorWindows(ctx, start, since, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.IsSortedFunc(l, func(a, b ErrorWindow) int { return cmp.Compare(a.At, b.At) }) || len(l) != len(want) {
			t.Fatalf("round %d: %d windows instead of %d", round, len(l), len(want))
		}
		for _, w := range l {
			if want[win{w.Host, w.App, w.At}] != w.N {
				t.Fatalf("round %d: %+v instead of %d", round, w, want[win{w.Host, w.App, w.At}])
			}
		}

		// the last records
		if len(f.Faults) > 0 {
			var ids []uint64
			for _, e := range evs {
				if e.TS < to && f.Match(e) {
					ids = append(ids, e.ID)
				}
			}
			slices.SortFunc(ids, func(a, b uint64) int { return cmp.Compare(evs[b-1].TS, evs[a-1].TS) })
			l, err := db.LastOf(ctx, &f, to, 3)
			if err != nil {
				t.Fatal(err)
			}
			if len(l) != min(3, len(ids)) {
				t.Fatalf("round %d: %d last records instead of %d", round, len(l), min(3, len(ids)))
			}
			for i, b := range l {
				var x []any
				if err := json.Unmarshal(b, &x); err != nil {
					t.Fatal(err)
				}
				id := evs[slices.IndexFunc(evs, func(e *event.Event) bool { return fmt.Sprint(e.ID) == fmt.Sprint(x[0]) })]
				if id.TS != evs[ids[i]-1].TS {
					t.Fatalf("round %d: record %d is of %d, not %d", round, i, id.TS, evs[ids[i]-1].TS)
				}
			}
		}
	}

	// times without logs
	from := time.UnixMilli(now - 7*86400_000).Truncate(time.Minute)
	seen := map[[2]string]map[int64]bool{}
	for _, e := range evs {
		if e.TS < from.UnixMilli() {
			continue
		}
		for _, k := range [][2]string{{e.Host, e.App}, {e.Host, "all of it"}} {
			if seen[k] == nil {
				seen[k] = map[int64]bool{}
			}
			seen[k][e.TS/minute] = true
		}
	}
	gaps, err := db.Gaps(ctx, from)
	if err != nil || len(gaps) != len(seen) {
		t.Fatalf("%v, %d sources instead of %d", err, len(gaps), len(seen))
	}
	for _, g := range gaps {
		k := [2]string{g.Host, g.App}
		if g.Whole {
			k[1] = "all of it"
		}
		m := slices.Sorted(maps.Keys(seen[k]))
		var want [][2]int64
		for i := range m {
			if i > 0 {
				want = append(want, [2]int64{m[i] - m[i-1], m[i]})
			}
		}
		want = append(want, [2]int64{0, m[0]})
		slices.SortFunc(want, func(a, b [2]int64) int { return cmp.Or(cmp.Compare(b[0], a[0]), cmp.Compare(b[1], a[1])) })
		if want = want[:min(8, len(want))]; g.First != m[0]*60 || !slices.Equal(g.Gaps, want) {
			t.Fatalf("%v: %d %v\nwant %d %v", k, g.First, g.Gaps, m[0]*60, want)
		}
	}
}
