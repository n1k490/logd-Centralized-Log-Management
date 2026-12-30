package watch

import (
	"slices"
	"time"

	"logd/internal/store"
)

const (
	week    = 7 * 24 * time.Hour // so much of the past is looked at
	window  = 5 * time.Minute    // errors are compared in pieces of this size
	learned = 24 * time.Hour     // a source is known well enough after this time
)

// Key names a source: an application of a server, a whole server (App is empty), or an application on all servers (Host is empty).
type Key struct{ Host, App string }

// Window is the number of errors in five minutes of the past.
type Window struct {
	At int64 // unix seconds, a multiple of 300
	N  int
}

// Gap tells how a source has sent logs so far.
type Gap struct {
	First int64 // unix seconds, the first log, at most a week ago
	Usual int   // minutes without logs that nobody has to worry about
}

// History is what the database knows about the last week.
type History struct {
	Errors map[Key][]Window // only those with errors, the oldest first
	Gaps   map[Key]Gap
}

type span struct{ From, To int64 } // unix seconds

// Build puts together what the database has told. off are the times when logd did not run.
func Build(errors []store.ErrorWindow, sources []store.SourceGaps, off []span, now time.Time) *History {
	h := &History{map[Key][]Window{}, map[Key]Gap{}}
	add := func(k Key, w store.ErrorWindow) {
		l := h.Errors[k]
		if n := len(l); n > 0 && l[n-1].At == w.At {
			l[n-1].N += w.N
		} else {
			l = append(l, Window{w.At, w.N})
		}
		h.Errors[k] = l
	}
	for _, w := range errors { // they are in the order of the time
		add(Key{w.Host, w.App}, w)
		add(Key{"", w.App}, w)
	}
	for _, s := range sources {
		g := Gap{First: s.First}
		n := int((now.Unix() - s.First) / (48 * 3600)) // so many of the longest ones are perhaps problems: more in a longer time
		for _, x := range s.Gaps {
			from, to := (x[1]-x[0])*60, x[1]*60
			if slices.ContainsFunc(off, func(o span) bool { return o.To > from && o.From < to }) {
				continue
			}
			if n--; n < 0 {
				g.Usual = int(x[0])
				break
			}
		}
		if s.Whole {
			h.Gaps[Key{s.Host, ""}] = g
			continue
		}
		h.Gaps[Key{s.Host, s.App}] = g
		all, ok := h.Gaps[Key{"", s.App}]
		if !ok || g.First < all.First {
			h.Gaps[Key{"", s.App}] = Gap{First: g.First}
		}
	}
	return h
}

// knows tells whether a source sends logs for long enough to say what is usual.
func (h *History) knows(k Key, now time.Time) bool {
	g, ok := h.Gaps[k]
	return ok && now.Unix()-g.First >= int64(learned/time.Second)
}

// usual returns the number of errors in five minutes that nobody has to worry about. known is the time that this is based on.
//
// It is the number that was exceeded in less than one percent of the last week. Times with an alert do not count, otherwise
// a long problem would soon be usual. But what comes at the same time of the day for the second time, like the errors of a job
// at night, is usual too.
func (h *History) usual(k Key, now time.Time, alerts []span) (n int, known time.Duration) {
	g, ok := h.Gaps[k]
	if !ok {
		return 0, 0
	}
	sec := now.Unix()
	from := max(g.First, sec-int64(week/time.Second))
	known = time.Duration(sec-from) * time.Second
	const five = int64(window / time.Second)
	var all []int
	var days [8]int
	for _, w := range h.Errors[k] {
		if w.At < from-five || w.At+five > sec {
			continue
		}
		day := (sec - w.At + 12*3600) / 86400 // the same time so many days ago, or near to it
		if off := sec - w.At - day*86400; day >= 1 && day < 8 && off < 35*60 && off > -35*60 {
			days[day] = max(days[day], w.N)
		}
		if !slices.ContainsFunc(alerts, func(s span) bool { return w.At+five > s.From && w.At < s.To }) {
			all = append(all, w.N)
		}
	}
	slices.Sort(all)
	if rare := int((sec - from) / five / 100); rare < len(all) {
		n = all[len(all)-1-rare]
	}
	slices.Sort(days[:])
	return max(n, days[len(days)-2]), known
}
