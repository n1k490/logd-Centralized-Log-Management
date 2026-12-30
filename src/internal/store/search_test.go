package store

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"logd/internal/filter"
)

// Whatever the logs look like: the parts follow each other without a gap, and nothing that is stored is left out.
func TestNext(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	base := int64(1_798_000_200_000) / five * five
	for round := range 20000 {
		var l []piece
		for at := base; at < base+60*five; at += five {
			if r.IntN(3) > 0 {
				l = append(l, piece{at, 1 + int64(r.ExpFloat64()*1000)})
			}
		}
		s := Search{F: &filter.Filter{}, From: base + r.Int64N(30*five), Old: r.IntN(2) == 0}
		s.To = s.From + 1 + r.Int64N(40*five)
		border := int64(0)
		if r.IntN(2) == 0 {
			border = base + r.Int64N(60)*five
		}
		want := 1 + r.Int64N(4000)
		var covered [][2]int64
		at, legs := s.start(), 0
		for at != s.end() {
			g := s.next(l, at, want, border)
			if legs++; legs > 100000 || g.From >= g.To || (s.Old && g.From != at) || (!s.Old && g.To != at) {
				t.Fatalf("round %d: %+v after %d", round, g, at)
			}
			if g.n > 0 {
				if g.lo < g.From || g.hi > g.To || g.lo >= g.hi {
					t.Fatalf("round %d: the logs are outside: %+v", round, g)
				}
				if !s.Old && g.hi > border && g.lo < border {
					t.Fatalf("round %d: over the border %d: %+v", round, border, g)
				}
				if g.n > 2*want && g.hi-g.lo > 1000 {
					t.Fatalf("round %d: too much at once (%d): %+v", round, want, g)
				}
				covered = append(covered, [2]int64{g.lo, g.hi})
			}
			if at = g.From; s.Old {
				at = g.To
			}
		}
		for _, p := range l {
			for _, ms := range []int64{max(p.at, s.From), min(p.at+five, s.To) - 1, (max(p.at, s.From) + min(p.at+five, s.To)) / 2} {
				if ms < max(p.at, s.From) || ms >= min(p.at+five, s.To) {
					continue
				}
				n := 0
				for _, c := range covered {
					if c[0] <= ms && ms < c[1] {
						n++
					}
				}
				if n != 1 {
					t.Fatalf("round %d: %d was looked at %d times", round, ms, n)
				}
			}
		}
	}
}

func TestFresh(t *testing.T) {
	now := int64(1_798_000_234_567)
	s := Search{From: now - 3600_000, To: now + 1}
	at := now / five * five
	l := s.fresh([]piece{{at - 10*five, 7}, {at - five, 9}}, now)
	if want := []piece{{at - 10*five, 7}, {at - 2*five, 1}, {at - five, 9}, {at, 1}}; !slices.Equal(l, want) {
		t.Error(l, want)
	}
	s = Search{From: now - 3600_000, To: at - 5*five}
	if l := s.fresh(nil, now); l != nil {
		t.Error(l) // the end lies before
	}
}

func TestAxis(t *testing.T) {
	tbilisi, _ := time.LoadLocation("Asia/Tbilisi")
	berlin, _ := time.LoadLocation("Europe/Berlin") // has summer time
	r := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		loc := []*time.Location{tbilisi, berlin, time.UTC}[r.IntN(3)]
		from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli() + r.Int64N(365*24*3600*1000)
		to := from + 1 + int64(r.ExpFloat64()*float64([]int64{1000, 60_000, 3600_000, 86400_000, 90 * 86400_000}[r.IntN(5)]))
		n := 20 + r.IntN(300)
		a := NewAxis(from, to, n, loc)
		e := a.Edges
		if len(e) < 2 || len(e)-1 > n && e[1]-e[0] < 25*86400_000 || e[0] > from || e[len(e)-1] < to || e[1] <= from || e[len(e)-2] >= to {
			t.Fatalf("%d..%d with %d bars: %v", from, to, n, e)
		}
		for i := 1; i < len(e); i++ {
			if e[i] <= e[i-1] || (e[i]-e[0])%a.unit != 0 {
				t.Fatalf("%v, unit %d", e, a.unit)
			}
			if a.bar(e[i]-1) != i-1 || i < len(e)-1 && a.bar(e[i]) != i {
				t.Fatalf("bar of %d in %v", e[i], e)
			}
			if days := e[1]-e[0] >= 23*3600_000; days {
				if x := time.UnixMilli(e[i]).In(loc); x.Hour()+x.Minute()+x.Second() != 0 {
					t.Fatalf("%v is not midnight", x)
				}
			}
		}
	}
}
