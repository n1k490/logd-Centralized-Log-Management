package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"logd/internal/event"
	"logd/internal/filter"
	"logd/internal/say"
)

// Exception says which errors nobody wants to hear about. Their logs are stored like all others.
type Exception struct {
	No    int    `json:"no"`
	Kind  ID     `json:"kind,omitempty"`  // only this error
	Title string `json:"title,omitempty"` // its text, for people
	Text  string `json:"text,omitempty"`  // or every error with this text, written as in the search
	Regex bool   `json:"regex,omitempty"`
	Host  string `json:"host,omitempty"` // only from there; empty: from everywhere
	App   string `json:"app,omitempty"`
	Until int64  `json:"until,omitempty"` // unix ms, 0: for good
	Note  string `json:"note,omitempty"`  // why
	By    string `json:"by"`
	At    int64  `json:"at"`
}

// Over tells whether the time of an exception has ended.
func (x *Exception) Over(ms int64) bool { return x.Until != 0 && ms >= x.Until }

func (x *Exception) filter() (f filter.Filter, err error) {
	f.Text, f.Regex = x.Text, x.Regex
	return f, f.Prepare()
}

// Check finds mistakes before an exception is saved.
func (x *Exception) Check() error {
	switch {
	case x.Kind == 0 && strings.TrimSpace(x.Text) == "" && x.Host == "" && x.App == "":
		return say.T("Write a text or choose a server or an application")
	case x.Kind != 0 && x.Text != "":
		return say.T("Choose either one error or a text")
	case len(x.Text) > 2000 || len(x.App) > 200 || len(x.Host) > 100 || utf8.RuneCountInString(x.Note) > 300:
		return say.T("The text is too long")
	case strings.ContainsFunc(x.Note+x.App+x.Host, unicode.IsControl):
		return say.T("The name is too long or has a character that is not allowed")
	}
	f, err := x.filter()
	if err == nil && x.Text != "" && x.Kind == 0 && f.Pattern == "" && len(f.Want) == 0 {
		err = say.T("Write a text or choose a server or an application")
	}
	return err
}

// Hits tells how often an exception was used.
type Hits struct {
	N    int64 `json:"n"`
	Last int64 `json:"last"` // unix ms
}

type hits struct{ n, last atomic.Int64 }

type rule struct {
	Exception
	f    filter.Filter
	hits *hits
}

func (r *rule) hit(ms int64) {
	r.hits.n.Add(1)
	r.hits.last.Store(ms)
}

func (r *rule) from(host, app string) bool {
	return (r.Host == "" || r.Host == host) && (r.App == "" || r.App == app)
}

type rules struct {
	kinds map[ID][]*rule
	texts []*rule
	rest  []*rule // whole servers and applications
}

// Tracker looks at all new logs. It finds the errors, gives each one its number, and counts what comes in the last minutes.
type Tracker struct {
	*Groups
	Since time.Time // errors have numbers since then

	rules atomic.Pointer[rules]
	mu    sync.RWMutex
	hits  map[int]*hits
	from  map[[2]string]*tally
}

const Minutes = 5 // Recent counts the errors of so many minutes

// tally counts the errors of one application of one server.
type tally struct {
	mu    sync.Mutex
	total int64 // since the start
	at    [Minutes + 1]struct {
		minute int64
		n      int
		by     map[ID]int
	}
}

func NewTracker() *Tracker {
	t := &Tracker{Groups: New(), Since: time.Now(), hits: map[int]*hits{}, from: map[[2]string]*tally{}}
	t.rules.Store(&rules{})
	t.Keep = func(id ID) bool { return len(t.rules.Load().kinds[id]) > 0 }
	return t
}

// SetExceptions replaces the exceptions.
func (t *Tracker) SetExceptions(list []Exception) {
	x := &rules{kinds: map[ID][]*rule{}}
	t.mu.Lock()
	defer t.mu.Unlock()
	have := map[int]bool{}
	for _, e := range list {
		f, err := e.filter()
		if err != nil {
			continue // was checked before
		}
		have[e.No] = true
		if t.hits[e.No] == nil {
			t.hits[e.No] = &hits{}
		}
		r := &rule{e, f, t.hits[e.No]}
		switch {
		case e.Kind != 0:
			x.kinds[e.Kind] = append(x.kinds[e.Kind], r)
		case e.Text != "":
			x.texts = append(x.texts, r)
		default:
			x.rest = append(x.rest, r)
		}
	}
	for no := range t.hits {
		if !have[no] {
			delete(t.hits, no)
		}
	}
	t.rules.Store(x)
}

// Hits returns how often every exception was used, by its number.
func (t *Tracker) Hits() map[int]Hits {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := map[int]Hits{}
	for no, h := range t.hits {
		out[no] = Hits{h.n.Load(), h.last.Load()}
	}
	return out
}

// Quiet tells whether there is an exception for an error.
func (t *Tracker) Quiet(id ID, host, app string, ms int64) bool {
	return t.rules.Load().quiet(id, host, app, ms) != nil
}

func (x *rules) quiet(id ID, host, app string, ms int64) *rule {
	for _, l := range [][]*rule{x.kinds[id], x.rest} {
		for _, r := range l {
			if r.from(host, app) && !r.Over(ms) {
				return r
			}
		}
	}
	return nil
}

// Take looks at new events before anybody else sees them.
func (t *Tracker) Take(evs []*event.Event) {
	x := t.rules.Load()
next:
	for _, e := range evs {
		if e.Level < event.Error {
			continue
		}
		for _, r := range x.texts {
			if r.from(e.Host, e.App) && !r.Over(e.Recv) && r.f.Match(e) {
				r.hit(e.Recv)
				continue next
			}
		}
		id := t.Of(e)
		if id == 0 {
			continue
		}
		e.Fault = uint64(id)
		if r := x.quiet(id, e.Host, e.App, e.Recv); r != nil {
			r.hit(e.Recv)
		} else if !e.Late {
			t.tally(e.Host, e.App).add(id, e.Recv/60000)
		}
	}
}

func (t *Tracker) tally(host, app string) *tally {
	k := [2]string{host, app}
	t.mu.RLock()
	c := t.from[k]
	t.mu.RUnlock()
	if c != nil {
		return c
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if c = t.from[k]; c == nil {
		if len(t.from) >= 20000 { // a sender that invents names
			clear(t.from)
		}
		c = &tally{}
		t.from[k] = c
	}
	return c
}

func (c *tally) add(id ID, minute int64) {
	c.mu.Lock()
	b := &c.at[minute%int64(len(c.at))]
	if b.minute != minute {
		b.minute, b.n = minute, 0
		if len(b.by) > 100 {
			b.by = nil
		}
		clear(b.by)
	}
	if b.by == nil {
		b.by = map[ID]int{}
	}
	c.total++
	b.n++
	b.by[id]++
	c.mu.Unlock()
}

// Burst is what has come from one application of one server in the last minutes.
type Burst struct {
	Host, App string
	N         int
	By        map[ID]int
	Total     int64 // since the start of the program
}

// Recent returns the errors of the last five minutes: the running one and four before it. Old logs that came late are not counted.
func (t *Tracker) Recent(now time.Time) (out []Burst) {
	last := now.UnixMilli() / 60000
	t.mu.RLock()
	defer t.mu.RUnlock()
	for k, c := range t.from {
		b := Burst{Host: k[0], App: k[1], By: map[ID]int{}}
		c.mu.Lock()
		b.Total = c.total
		for i := range c.at {
			if m := &c.at[i]; m.minute > last-Minutes && m.minute <= last {
				b.N += m.n
				for id, n := range m.by {
					b.By[id] += n
				}
			}
		}
		c.mu.Unlock()
		if b.N > 0 {
			out = append(out, b)
		}
	}
	return out
}

/* ---------- file ---------- */

type file struct {
	Since  int64           `json:"since"` // unix ms
	Hits   map[int]Hits    `json:"hits,omitempty"`
	Groups json.RawMessage `json:"groups"`
}

// Dump returns everything that has to be known after a restart.
func (t *Tracker) Dump() ([]byte, error) {
	b, _ := t.Groups.Dump()
	return json.Marshal(file{t.Since.UnixMilli(), t.Hits(), b})
}

// Load reads what Dump has written. If the file is damaged, all errors are new again.
func (t *Tracker) Load(path string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var f file
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err == nil {
		err = t.Groups.load(f.Groups)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	t.Since = time.UnixMilli(f.Since)
	t.mu.Lock()
	for no, h := range f.Hits {
		x := &hits{}
		x.n.Store(h.N)
		x.last.Store(h.Last)
		t.hits[no] = x
	}
	t.mu.Unlock()
	return nil
}
