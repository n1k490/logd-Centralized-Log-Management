package store

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"logd/internal/event"
	"logd/internal/say"
)

// Rule says how long logs are kept. Rule 1 is the default for everything, all others are exceptions.
type Rule struct {
	ID      uint16 `json:"id"`
	Host    string `json:"host"`    // empty: every server
	App     string `json:"app"`     // empty: every application
	Hot     int    `json:"hot"`     // time in the fast table
	Unit    string `json:"unit"`    // unit of Hot: h or d
	Archive int    `json:"archive"` // days in the archive after that, 0: no archive
}

const DefaultRule = 1

func (r Rule) hot() time.Duration {
	if r.Unit == "h" {
		return time.Duration(r.Hot) * time.Hour
	}
	return time.Duration(r.Hot) * 24 * time.Hour
}

func (r Rule) total() time.Duration { return r.hot() + time.Duration(r.Archive)*24*time.Hour }

// step is the size of the pieces that are deleted at once. Short times without an archive are cut by the hour,
// so that "24 hours" does not become 48.
func (r Rule) step() uint8 {
	if r.Archive == 0 && r.hot() <= 48*time.Hour {
		return 1
	}
	return 24
}

// CheckRules finds mistakes before rules are saved.
func CheckRules(list []Rule) error {
	if len(list) == 0 || list[0].ID != DefaultRule || list[0].Host != "" || list[0].App != "" {
		return say.T("The default rule is missing")
	}
	if len(list) > 500 {
		return say.T("There can be at most 500 rules")
	}
	seen := map[[2]string]bool{}
	for i, r := range list {
		if r.Unit != "h" && r.Unit != "d" {
			return say.T("The unit must be hours or days")
		}
		if r.Hot < 1 || r.Unit == "d" && r.Hot > 3650 || r.Hot > 3650*24 {
			return say.T("The time in fast search must be between 1 hour and 3650 days")
		}
		if r.Archive < 0 || r.Archive > 3650 {
			return say.T("The time in the archive can be at most 3650 days")
		}
		if len(r.Host) > 100 || len(r.App) > 200 || strings.ContainsAny(r.Host+r.App, "\n\t\x00") {
			return say.T("The name of the server or application is not valid")
		}
		k := [2]string{r.Host, r.App}
		if i > 0 && k == [2]string{} {
			return say.T("An exception needs a server or an application")
		}
		if seen[k] {
			return say.T("The same exception is there twice")
		}
		seen[k] = true
	}
	return nil
}

// ruleFor picks the most exact rule: server and application, then application, then server, then the default.
func ruleFor(list []Rule, host, app string) Rule {
	best, points := list[0], 0
	for _, r := range list[1:] {
		if r.Host != "" && r.Host != host || r.App != "" && r.App != app {
			continue
		}
		p := 0
		if r.App != "" {
			p += 2
		}
		if r.Host != "" {
			p++
		}
		if p > points {
			best, points = r, p
		}
	}
	return best
}

func ruleByID(list []Rule, id uint16) Rule {
	for _, r := range list {
		if r.ID == id {
			return r
		}
	}
	return list[0] // the exception was deleted, so the default counts
}

// Placer finds the partition for every event. It is safe for use by many goroutines.
type Placer struct {
	Loc *time.Location
	set atomic.Pointer[ruleSet]
}

type ruleSet struct {
	rules []Rule
	mu    sync.RWMutex
	known map[[2]string]Rule
	day   atomic.Pointer[span]
	hour  atomic.Pointer[span]
}

type span struct{ from, to int64 } // unix ms

func (p *Placer) SetRules(list []Rule) {
	p.set.Store(&ruleSet{rules: list, known: map[[2]string]Rule{}})
}

func (p *Placer) Place(e *event.Event) Place {
	s := p.set.Load()
	k := [2]string{e.Host, e.App}
	s.mu.RLock()
	r, ok := s.known[k]
	s.mu.RUnlock()
	if !ok {
		r = ruleFor(s.rules, e.Host, e.App)
		s.mu.Lock()
		if len(s.known) > 50000 {
			clear(s.known)
		}
		s.known[k] = r
		s.mu.Unlock()
	}
	step, cache := r.step(), &s.day
	if step == 1 {
		cache = &s.hour
	}
	c := cache.Load()
	if c == nil || e.Recv < c.from || e.Recv >= c.to {
		from := partStart(time.UnixMilli(e.Recv), step, p.Loc)
		c = &span{from.UnixMilli(), partEnd(from, step, p.Loc).UnixMilli()}
		cache.Store(c)
	}
	return Place{r.ID, uint32(c.from / 1000), step}
}

func partStart(t time.Time, step uint8, loc *time.Location) time.Time {
	t = t.In(loc)
	if step == 1 {
		return t.Add(-time.Duration(t.Minute())*time.Minute - time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
	}
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

func partEnd(from time.Time, step uint8, loc *time.Location) time.Time {
	if step == 1 {
		return from.Add(time.Hour)
	}
	f := from.In(loc)
	return time.Date(f.Year(), f.Month(), f.Day()+1, 0, 0, 0, 0, loc)
}
