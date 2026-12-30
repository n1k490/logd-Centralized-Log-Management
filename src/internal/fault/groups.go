package fault

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"logd/internal/event"
)

const (
	maxGroups = 20000
	maxAlike  = 300    // different texts of the same shape; more is only noise
	maxExact  = 200000 // texts whose group is known at once
)

// ID is the number of a group. In JSON it is written in hex, because JavaScript has no numbers of this size.
type ID uint64

func (id ID) String() string { return fmt.Sprintf("%016x", uint64(id)) }

func (id ID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *ID) UnmarshalText(b []byte) error {
	n, err := strconv.ParseUint(string(b), 16, 64)
	*id = ID(n)
	return err
}

// Group is one kind of error: all records that differ only in what changes every time.
type Group struct {
	ID     ID          `json:"id"`
	Into   ID          `json:"into,omitempty"` // the group that took this one over
	App    string      `json:"app"`
	Logger string      `json:"logger,omitempty"`
	Level  event.Level `json:"level"`
	Text   []string    `json:"text"`            // the first line in pieces: what stands before a word, the word, and so on; "…" is a gap
	Lead   bool        `json:"lead,omitempty"`  // it begins with a number that says nothing, like "77#0: *5 " in the logs of nginx
	Class  string      `json:"class,omitempty"` // the exception that caused it
	Cause  []string    `json:"cause,omitempty"` // its message, in pieces like Text
	Place  string      `json:"place,omitempty"` // in the program
	Base   ID          `json:"base"`
	First  int64       `json:"first"` // unix ms
	Last   int64       `json:"last"`
	N      int64       `json:"n"`              // records since the first one
	Rest   bool        `json:"rest,omitempty"` // everything of this shape that is too different

	words []uint64
	solid int // words that are not gaps
	last  atomic.Int64
	n     atomic.Int64
}

func pieces(s string, l []word) []string {
	if len(l) == 0 {
		return nil
	}
	out := make([]string, 0, 2*len(l)+1)
	at := l[0].from
	if at > 0 && strings.IndexByte("\"'([{<", s[at-1]) >= 0 {
		at--
	}
	for i := range l {
		out = append(out, strings.ToValidUTF8(s[at:l[i].from], "?"), strings.ToValidUTF8(l[i].show(s), "?"))
		at = l[i].to
	}
	end := at
	for end < len(s) && end < at+3 && strings.IndexByte("\"')]}>", s[end]) >= 0 { // the end of "(attempt 3)"
		end++
	}
	return append(out, s[at:end])
}

// Describe returns what can be said about an error from one record, or nil if the record is not an error by itself.
func Describe(e *event.Event) *Group {
	var x sign
	if !x.read(e) {
		return nil
	}
	return x.group(e)
}

func (x *sign) group(e *event.Event) *Group {
	f := &Group{ID: ID(x.id()), App: e.App, Logger: x.logger, Level: e.Level, Class: x.class, Place: x.place, Base: ID(x.base), First: e.TS,
		Text: pieces(x.first, x.words[:x.n]), Cause: pieces(x.text, x.words[x.n:]), Lead: x.n > 1 && x.words[0].hash == 0 && counter(x.first[x.words[0].from:x.words[0].to])}
	f.hashes()
	return f
}

// counter tells whether a text has only digits and signs, but is not an address or a time.
func counter(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; letter(c) || c >= utf8.RuneSelf || c == '/' {
			return false
		}
	}
	return strings.Count(s, ".") < 2 && strings.Count(s, ":") < 2
}

func (g *Group) hashes() {
	g.words = g.words[:0]
	for _, l := range [][]string{g.Text, g.Cause} {
		for i := 1; i < len(l); i += 2 {
			if l[i] == gap {
				g.words = append(g.words, 0)
			} else {
				g.words = append(g.words, hashOf(l[i]))
			}
		}
	}
	g.solid = solid(g.words, 0, g.Class != "")
}

// solid counts the words that stay the same. An exception counts too, its name and its place are always equal.
func solid(l []uint64, gaps uint64, exception bool) (n int) {
	for i, h := range l {
		if h != 0 && gaps>>i&1 == 0 {
			n++
		}
	}
	return n + 2*boolInt(exception)
}

// Title is the text for people.
func (g *Group) Title() string {
	if g.Lead && len(g.Text) > 3 {
		return strings.TrimLeft(strings.Join(g.Text[2:], ""), " :,;-)]")
	}
	return strings.Join(g.Text, "")
}

func (g *Group) CauseText() string { return strings.Join(g.Cause, "") }

// Line is everything in one line: the text and the exception.
func (g *Group) Line() string {
	s := g.Class[strings.LastIndexByte(g.Class, '.')+1:]
	for i, t := range []string{g.CauseText(), g.Title()} {
		if t != "" && s != "" {
			s = []string{s + ": " + t, t + ": " + s}[i]
		} else {
			s += t
		}
	}
	return s
}

func (g *Group) LastSeen() int64 { return g.last.Load() }

func (g *Group) seen(ts int64) {
	g.n.Add(1)
	for {
		old := g.last.Load()
		if ts <= old || g.last.CompareAndSwap(old, ts) {
			return
		}
	}
}

// Groups knows every kind of error that has come.
type Groups struct {
	Keep func(ID) bool // groups that must stay as they are, because somebody has made an exception for them

	mu    sync.RWMutex
	all   map[ID]*Group
	exact map[uint64]*Group // by the number of the text, only groups that are in use
	alike map[uint64][]*Group
	fresh []*Group // new since the last call of Fresh
	dirty bool
	signs sync.Pool
}

func New() *Groups {
	return &Groups{all: map[ID]*Group{}, exact: map[uint64]*Group{}, alike: map[uint64][]*Group{}, signs: sync.Pool{New: func() any { return &sign{} }}}
}

// Of returns the group of an error, or 0 if the record is only a part of an error.
func (g *Groups) Of(e *event.Event) ID {
	x := g.signs.Get().(*sign)
	defer g.signs.Put(x)
	if !x.read(e) {
		return 0
	}
	id := x.id()
	g.mu.RLock()
	f := g.exact[id]
	g.mu.RUnlock()
	if f == nil {
		f = g.learn(x, id, e)
	}
	f.seen(e.TS)
	return f.ID
}

func (g *Groups) learn(x *sign, id uint64, e *event.Event) *Group {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f := g.exact[id]; f != nil {
		return f
	}
	if len(g.exact) >= maxExact {
		clear(g.exact)
		for _, l := range g.alike {
			for _, f := range l {
				g.exact[uint64(f.ID)] = f
			}
		}
	}
	same := g.alike[x.base]
	for _, f := range same {
		if f.fits(x.words) {
			g.exact[id] = f
			return f
		}
	}
	g.dirty = true
	if len(g.all) >= maxGroups {
		g.forget(len(g.all) - maxGroups*9/10)
		same = g.alike[x.base]
	}
	f := x.group(e)
	if len(same) >= maxAlike {
		for _, l := range [][]string{f.Text, f.Cause} {
			for i := 1; i < len(l); i += 2 {
				l[i] = gap
			}
		}
		f.ID, f.Rest = ID(number(x.base, make([]word, len(x.words)))), true
		f.hashes()
	}
	if old := g.all[f.ID]; old != nil { // it was taken over and is alone again, or everything else of this shape
		old.Into = 0
		f = old
	} else {
		g.fresh = append(g.fresh, f)
	}
	g.all[f.ID], g.exact[id], g.exact[uint64(f.ID)] = f, f, f
	g.alike[x.base] = append(same, f)
	if in := g.under(f, same); len(in) > 0 { // "user 15 not found" shows that "user nika not found" has a name in the same place
		return g.join(append(in, f), 0)
	}
	if w := g.merge(f, same); w != nil {
		g.exact[id] = w
		return w
	}
	return f
}

// fits tells whether a text belongs to the group: it has the same words, and anything where the group has a gap.
// If the group has only one real word, its gaps stand for numbers only: "job 15 failed" says nothing about "payment failed".
func (g *Group) fits(l []word) bool {
	for i, h := range g.words {
		if h != l[i].hash && (h != 0 || g.solid < 2 && !g.Rest) {
			return false
		}
	}
	return true
}

// under returns the groups that have only a word where f has a gap.
func (g *Groups) under(f *Group, others []*Group) (in []*Group) {
	l := make([]word, len(f.words))
	for _, o := range others {
		for i, h := range o.words {
			l[i].hash = h
		}
		if o != f && f.fits(l) && (g.Keep == nil || !g.Keep(o.ID)) {
			in = append(in, o)
		}
	}
	return in
}

// merge looks for groups that differ from f only in the same few places. If there are many of them, these places have names
// or something else that changes: "user nika not found", "user giorgi not found". One group with gaps takes all of them over.
func (g *Groups) merge(f *Group, others []*Group) *Group {
	n := len(f.words)
	if n < 2 || len(others) < 5 {
		return nil
	}
	type other struct {
		*Group
		diff uint64 // places where it differs
	}
	var list []other
	var masks []uint64
	for _, o := range others {
		m := uint64(0)
		for i, h := range o.words {
			if h != f.words[i] && h != 0 {
				m |= 1 << i
			}
		}
		if m == 0 || bits.OnesCount64(m) > n/2 || g.Keep != nil && g.Keep(o.ID) {
			continue
		}
		list = append(list, other{o, m})
		if !slices.Contains(masks, m) {
			masks = append(masks, m)
		}
	}
	slices.SortFunc(masks, func(a, b uint64) int {
		return cmp.Or(cmp.Compare(bits.OnesCount64(a), bits.OnesCount64(b)), cmp.Compare(a, b))
	})
	for _, m := range masks {
		var in []*Group
		for _, o := range list {
			if o.diff&^m == 0 {
				in = append(in, o.Group)
			}
		}
		need := needed(solid(f.words, m, f.Class != ""), bits.OnesCount64(m))
		if need == 0 || len(in)+1 < need {
			continue
		}
		vary := true
		for i := range f.words {
			if m>>i&1 == 1 {
				seen := map[uint64]bool{f.words[i]: true}
				for _, o := range in {
					seen[o.words[i]] = true
				}
				vary = vary && len(seen) >= max(4, need/2)
			}
		}
		if vary {
			return g.join(append(in, f), m)
		}
	}
	return nil
}

// needed says how many different texts prove that a place changes every time. The fewer words stay, the more it takes:
// "payment failed", "refund failed" and "export failed" are different errors.
func needed(words, gaps int) int {
	n := 0
	switch {
	case words < gaps || words == 0:
		return 0
	case words >= 3:
		n = 6
	case words == 2:
		n = 20
	default:
		n = 60
	}
	return n + (gaps-1)*2
}

func (g *Groups) join(in []*Group, gaps uint64) *Group {
	f := in[len(in)-1]
	w := &Group{App: f.App, Logger: f.Logger, Level: f.Level, Class: f.Class, Place: f.Place, Base: f.Base, Lead: f.Lead, Text: slices.Clone(f.Text), Cause: slices.Clone(f.Cause), First: f.First, Last: f.Last}
	words := make([]word, len(f.words))
	for i := range f.words {
		words[i].hash = f.words[i]
		for _, o := range in {
			if o.words[i] == 0 {
				gaps |= 1 << i
			}
		}
		if gaps>>i&1 == 1 {
			words[i].hash = 0
			if at := 2*i + 1; at < len(w.Text) {
				w.Text[at] = gap
			} else {
				w.Cause[at-max(1, len(w.Text))+boolInt(len(w.Text) == 0)] = gap
			}
		}
	}
	w.ID = ID(number(uint64(f.Base), words))
	if old := g.all[w.ID]; old != nil {
		old.Into = 0
		w = old
	}
	w.hashes()
	g.all[w.ID] = w
	for _, o := range in {
		if o == w {
			continue
		}
		o.Into = w.ID
		w.First = min(w.First, o.First)
		w.Level = max(w.Level, o.Level)
		w.n.Add(o.n.Load())
		w.last.Store(max(w.last.Load(), o.last.Load()))
		g.fresh = slices.DeleteFunc(g.fresh, func(x *Group) bool { return x == o })
	}
	g.alike[uint64(f.Base)] = append(slices.DeleteFunc(g.alike[uint64(f.Base)], func(x *Group) bool { return x == w || slices.Contains(in, x) }), w)
	for id, o := range g.exact {
		if o.Into == w.ID {
			g.exact[id] = w
		}
	}
	g.exact[uint64(w.ID)] = w
	return w
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// forget drops the n groups that have not come for the longest time.
func (g *Groups) forget(n int) {
	list := make([]*Group, 0, len(g.all))
	for _, f := range g.all {
		list = append(list, f)
	}
	slices.SortFunc(list, func(a, b *Group) int { return cmp.Compare(a.last.Load(), b.last.Load()) })
	for _, f := range list[:min(n, len(list))] {
		if g.Keep != nil && g.Keep(f.ID) {
			continue
		}
		delete(g.all, f.ID)
		g.alike[uint64(f.Base)] = slices.DeleteFunc(g.alike[uint64(f.Base)], func(x *Group) bool { return x == f })
	}
	for id, f := range g.exact {
		if g.all[f.ID] != f {
			delete(g.exact, id)
		}
	}
}

// Get returns the group that has taken over what the given number stands for, or nil.
func (g *Groups) Get(id ID) *Group {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.get(id)
}

func (g *Groups) get(id ID) *Group {
	f := g.all[id]
	for i := 0; f != nil && f.Into != 0 && i < 100; i++ {
		n := g.all[f.Into]
		if n == nil {
			break
		}
		f = n
	}
	return f
}

// Family returns all numbers under which records of a group are stored: its own and those of the groups that it has taken over.
func (g *Groups) Family(id ID) []ID {
	g.mu.RLock()
	defer g.mu.RUnlock()
	f := g.get(id)
	if f == nil {
		return []ID{id}
	}
	out := []ID{f.ID}
	for _, o := range g.all {
		if o != f && o.Into != 0 && g.get(o.ID) == f {
			out = append(out, o.ID)
		}
	}
	slices.Sort(out[1:])
	return out
}

// Moved tells for every number that is no longer used which group stands for it now.
func (g *Groups) Moved() map[ID]ID {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := map[ID]ID{}
	for id, f := range g.all {
		if f.Into != 0 {
			out[id] = g.get(id).ID
		}
	}
	return out
}

// Fresh returns the groups that have come for the first time since the last call.
func (g *Groups) Fresh() []*Group {
	g.mu.Lock()
	defer g.mu.Unlock()
	l := g.fresh
	g.fresh = nil
	return l
}

/* ---------- file ---------- */

// Dump writes everything that is known, for the next start. changed tells whether there are new groups since the last time.
func (g *Groups) Dump() (b []byte, changed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	list := make([]*Group, 0, len(g.all))
	for _, f := range g.all {
		f.N, f.Last = f.n.Load(), f.last.Load()
		list = append(list, f)
	}
	slices.SortFunc(list, func(a, b *Group) int { return cmp.Or(cmp.Compare(a.First, b.First), cmp.Compare(a.ID, b.ID)) })
	changed, g.dirty = g.dirty, false
	b = []byte{'['}
	for i, f := range list {
		if i > 0 {
			b = append(b, ',', '\n')
		}
		x, err := json.Marshal(f)
		if err != nil {
			continue
		}
		b = append(b, x...)
	}
	return append(b, ']', '\n'), changed
}

// Changed tells whether there are new groups since the last Dump.
func (g *Groups) Changed() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.dirty
}

// load reads what Dump has written.
func (g *Groups) load(b []byte) error {
	var list []*Group
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, f := range list {
		f.hashes()
		f.n.Store(f.N)
		f.last.Store(f.Last)
		g.all[f.ID] = f
	}
	for _, f := range list {
		if f.Into == 0 {
			g.alike[uint64(f.Base)] = append(g.alike[uint64(f.Base)], f)
			g.exact[uint64(f.ID)] = f
		} else {
			g.exact[uint64(f.ID)] = g.get(f.ID)
		}
	}
	return nil
}
