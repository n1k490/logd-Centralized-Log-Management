package watch

import (
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"logd/internal/event"
	"logd/internal/fault"
	"logd/internal/filter"
	"logd/internal/say"
)

// Settings say what people want to know. The zero value of a part means that nobody has changed it, see Fill.
type Settings struct {
	Errors   ErrorSettings  `json:"errors"`
	Silent   SilentSettings `json:"silent"`
	Disk     DiskSettings   `json:"disk"`
	System   Switch         `json:"system"`
	New      Switch         `json:"new"`
	Texts    []Rule         `json:"texts"`
	NextText int            `json:"next_text"`
}

type Switch struct {
	On bool `json:"on"`
}

type ErrorSettings struct {
	On    bool `json:"on"`
	Min   int  `json:"min"`   // errors in five minutes
	Times int  `json:"times"` // more than usual
}

type SilentSettings struct {
	On      bool  `json:"on"`
	Minutes int   `json:"minutes"`
	Apps    bool  `json:"apps"` // also single applications
	Skip    []Key `json:"skip"` // not these
}

type DiskSettings struct {
	On   bool `json:"on"`
	Free int  `json:"free"` // percent
}

// Rule is an alert about certain records.
type Rule struct {
	No      int    `json:"no"`
	Name    string `json:"name"`
	Query   string `json:"query"` // the filter as in the address of the page
	Count   int    `json:"count"` // so many records
	Minutes int    `json:"minutes"`
	Off     bool   `json:"off,omitempty"`
}

// Default is what counts until somebody changes it.
func Default() Settings {
	return Settings{Errors: ErrorSettings{true, 20, 3}, Silent: SilentSettings{true, 15, true, []Key{}}, Disk: DiskSettings{true, 10}, System: Switch{true}, Texts: []Rule{}, NextText: 1}
}

const (
	maxRules   = 50
	maxMinutes = 60
)

// Check finds mistakes before settings are saved.
func (s *Settings) Check() error {
	switch {
	case s.Errors.Min < 1 || s.Errors.Min > 1000000:
		return say.T("The number of errors must be between 1 and 1,000,000")
	case s.Errors.Times < 1 || s.Errors.Times > 1000:
		return say.T("Errors can be 1 to 1000 times more than usual")
	case s.Silent.Minutes < 2 || s.Silent.Minutes > 7*24*60:
		return say.T("The time without logs must be between 2 minutes and 7 days")
	case s.Disk.Free < 1 || s.Disk.Free > 90:
		return say.T("The free space must be between 1% and 90%")
	case len(s.Texts) > maxRules:
		return say.T("There can be at most {0} own alerts", maxRules)
	case len(s.Silent.Skip) > 5000:
		return say.T("The text is too long")
	}
	for _, r := range s.Texts {
		if err := r.Check(); err != nil {
			return err
		}
	}
	return nil
}

func (r *Rule) Check() error {
	if n := utf8.RuneCountInString(strings.TrimSpace(r.Name)); n == 0 || n > 80 || strings.ContainsFunc(r.Name, unicode.IsControl) {
		return say.T("The alert needs a name with at most 80 characters")
	}
	if r.Count < 1 || r.Count > 1000000 || r.Minutes < 1 || r.Minutes > maxMinutes {
		return say.T("An own alert needs at least 1 record in 1 to {0} minutes", maxMinutes)
	}
	if len(r.Query) > 8000 {
		return say.T("The text is too long")
	}
	_, err := r.filter()
	return err
}

func (r *Rule) filter() (f filter.Filter, err error) {
	q, err := url.ParseQuery(r.Query)
	if err != nil {
		return f, err
	}
	return filter.Read(q)
}

func (r *Rule) text(n int) say.Text {
	switch {
	case n == 1:
		return say.T("Such a record has arrived")
	case r.Minutes == 1:
		return say.T("{0} such records in one minute", n)
	}
	return say.T("{0} such records in {1} minutes", n, r.Minutes)
}

/* ---------- counting for the own rules ---------- */

type counter struct {
	Rule
	f atomic.Pointer[filter.Filter]

	mu   sync.Mutex
	last *event.Event
	at   [maxMinutes + 1]struct {
		minute int64
		n      int
	}
}

type own struct {
	list atomic.Pointer[[]*counter]
}

// set takes over changed rules and keeps the counters of all others. grouped tells the groups of the servers.
func (o *own) set(rules []Rule, grouped func() map[string]int) []*counter {
	var old []*counter
	if p := o.list.Load(); p != nil {
		old = *p
	}
	if slices.EqualFunc(old, rules, func(c *counter, r Rule) bool { return c.Rule == r }) {
		return old
	}
	var list []*counter
	for _, r := range rules {
		if i := slices.IndexFunc(old, func(c *counter) bool { return c.Rule == r }); i >= 0 {
			list = append(list, old[i])
			continue
		}
		f, err := r.filter()
		if err != nil {
			continue // was checked before
		}
		f.Grouped = grouped
		c := &counter{Rule: r}
		c.f.Store(&f)
		list = append(list, c)
	}
	o.list.Store(&list)
	return list
}

const oldest = 24 * time.Hour // a log that comes even later is not news

func (o *own) take(evs []*event.Event) {
	p := o.list.Load()
	if p == nil {
		return
	}
	for _, c := range *p {
		if c.Off {
			continue
		}
		f := c.f.Load()
		for _, e := range evs {
			if f.Match(e) && e.Recv-e.TS < oldest.Milliseconds() {
				c.add(e)
			}
		}
	}
}

// follow keeps a rule about one error working when another kind of error has taken it over.
func (c *counter) follow(get func(fault.ID) *fault.Group) {
	f := c.f.Load()
	for id := range f.Faults {
		if g := get(fault.ID(id)); g != nil && !f.Faults[uint64(g.ID)] {
			x := *f
			x.Faults = maps.Clone(f.Faults)
			x.Faults[uint64(g.ID)] = true
			c.f.Store(&x)
			f = &x
		}
	}
}

func (c *counter) add(e *event.Event) {
	m := e.Recv / 60000
	c.mu.Lock()
	b := &c.at[m%int64(len(c.at))]
	if b.minute != m {
		b.minute, b.n = m, 0
	}
	b.n++
	c.last = e
	c.mu.Unlock()
}

func (c *counter) count(now time.Time) (n int, last *event.Event) {
	m := now.UnixMilli() / 60000
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.at {
		if b := &c.at[i]; b.minute > m-int64(c.Minutes) && b.minute <= m {
			n += b.n
		}
	}
	return n, c.last
}
