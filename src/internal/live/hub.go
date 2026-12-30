// Package live sends events to everybody who is watching, straight from memory and without the database.
package live

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"logd/internal/event"
	"logd/internal/filter"
)

const (
	ringSize   = 500             // last events of every application, shown at once when somebody opens the page
	ringLeast  = 20              // with very many applications each keeps fewer, but at least so many
	ringMax    = 16000           // busy applications get more, so that at least reach is covered
	ringTotal  = 200000          // but all rings together have a limit
	ringBytes  = 1 << 30         // and this is the limit for their memory, the whole service has 4 GB
	reach      = 8 * time.Second // the database has everything that is older
	Seconds    = 60              // history of the small activity charts
	maxSources = 20000           // more only happens when a sender invents names
	waiting    = 2000            // events that may wait for one watcher; more than that no browser could show
)

type key struct{ host, app string }

type source struct {
	key
	mu       sync.Mutex
	hostname string
	ring     []*event.Event
	limit    int
	at       int  // the oldest event when the ring is full, the next one goes here
	lost     bool // there were older events, which only the database has now
	last     int64
	now, bad uint32 // lines and error lines of the running second
	n, e     [Seconds]uint32
}

func weight(e *event.Event) int64 { return int64(len(e.Msg)) + 300 }

func (s *source) put(e *event.Event, h *Hub) {
	h.bytes.Add(weight(e))
	if n := len(s.ring); n < s.limit {
		s.ring = append(s.ring, e)
		h.held.Add(1)
	} else if n < ringMax && e.Recv-s.ring[s.at].Recv < reach.Milliseconds() && h.held.Load() < ringTotal && h.bytes.Load() < ringBytes/2 {
		s.resize(n*2, h)
		s.ring = append(s.ring, e)
		h.held.Add(1)
	} else {
		h.bytes.Add(-weight(s.ring[s.at]))
		s.ring[s.at], s.lost = e, true
		s.at = (s.at + 1) % n
	}
	lines := uint32(1 + strings.Count(e.Msg, "\n"))
	s.now += lines
	if e.Level >= event.Error {
		s.bad += lines
	}
	s.last = e.Recv
	if e.Hostname != "" {
		s.hostname = e.Hostname
	}
}

// Hub knows all sources and all watchers.
type Hub struct {
	Boot string // different after every start

	mu      sync.RWMutex
	sources map[key]*source
	held    atomic.Int64 // events in all rings
	bytes   atomic.Int64 // and their memory
	size    atomic.Int64 // events of an application that is not busy

	subMu sync.Mutex
	subs  atomic.Pointer[[]*Sub]
}

func New() *Hub {
	b := make([]byte, 6)
	rand.Read(b)
	h := &Hub{Boot: hex.EncodeToString(b), sources: map[key]*source{}}
	h.size.Store(ringSize)
	h.subs.Store(&[]*Sub{})
	return h
}

func (h *Hub) source(host, app string) *source {
	k := key{host, app}
	h.mu.RLock()
	s := h.sources[k]
	h.mu.RUnlock()
	if s != nil {
		return s
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s = h.sources[k]; s == nil {
		if len(h.sources) >= maxSources {
			k = key{host: "...", app: "..."}
			if s = h.sources[k]; s != nil {
				return s
			}
		}
		s = &source{key: k, limit: int(h.size.Load())}
		h.sources[k] = s
	}
	return s
}

// Publish shows new events to all watchers. The events must not change afterwards.
func (h *Hub) Publish(evs []*event.Event) {
	for i := 0; i < len(evs); { // runs of the same source
		j := i + 1
		for j < len(evs) && evs[j].App == evs[i].App && evs[j].Host == evs[i].Host {
			j++
		}
		s := h.source(evs[i].Host, evs[i].App)
		s.mu.Lock()
		for _, e := range evs[i:j] {
			s.put(e, h)
		}
		s.mu.Unlock()
		i = j
	}
	for _, s := range *h.subs.Load() {
		s.offer(evs)
	}
}

/* ---------- watchers ---------- */

// Sub is one open live page.
type Sub struct {
	F     filter.Filter
	Ticks chan []byte // one message per second for the source list

	quiet   bool // only the source list, no events
	mu      sync.Mutex
	buf     []*event.Event
	dropped int
	sent    map[uint64]struct{} // events of the first screen, they may arrive a second time
}

func (s *Sub) offer(evs []*event.Event) {
	if s.quiet {
		return
	}
	s.mu.Lock()
	for _, e := range evs {
		if !s.F.Match(e) {
			continue
		}
		if len(s.sent) > 0 {
			if _, twice := s.sent[e.ID]; twice {
				continue
			}
		}
		s.buf = append(s.buf, e)
	}
	if n := len(s.buf) - waiting; n > 0 { // the newest are the interesting ones
		s.dropped += n
		s.buf = append(s.buf[:0], s.buf[n:]...)
	}
	s.mu.Unlock()
}

// Take returns what has come since the last call and how many events did not fit.
func (s *Sub) Take(into []*event.Event) (evs []*event.Event, dropped int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	evs = append(into[:0], s.buf...)
	clear(s.buf)
	s.buf = s.buf[:0]
	dropped, s.dropped = s.dropped, 0
	return evs, dropped
}

// Watch starts a watcher and returns the last n matching events that are still in memory, oldest first.
// Before them there may be more, but only the database has them.
func (h *Hub) Watch(f filter.Filter, n int, onlySources bool) (*Sub, []*event.Event) {
	s := &Sub{F: f, Ticks: make(chan []byte, 3), quiet: onlySources}
	s.mu.Lock() // events that arrive now wait until the first screen is known
	defer s.mu.Unlock()
	h.subMu.Lock()
	list := append(slices.Clone(*h.subs.Load()), s)
	h.subs.Store(&list)
	h.subMu.Unlock()
	if onlySources {
		return s, nil
	}
	first := h.last(&f, n)
	s.sent = make(map[uint64]struct{}, len(first))
	for _, e := range first {
		s.sent[e.ID] = struct{}{}
	}
	time.AfterFunc(3*time.Second, func() { s.mu.Lock(); s.sent = nil; s.mu.Unlock() })
	return s, first
}

func (h *Hub) Leave(s *Sub) {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	list := slices.DeleteFunc(slices.Clone(*h.subs.Load()), func(x *Sub) bool { return x == s })
	h.subs.Store(&list)
}

func (h *Hub) Watchers() int { return len(*h.subs.Load()) }

func (h *Hub) all() []*source {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*source, 0, len(h.sources))
	for _, s := range h.sources {
		out = append(out, s)
	}
	return out
}

func (h *Hub) last(f *filter.Filter, n int) (out []*event.Event) {
	from := uint64(0) // a full ring has forgotten older events, so the picture is only complete after its oldest one
	for _, s := range h.all() {
		if !f.Source(s.host, s.app) {
			continue
		}
		s.mu.Lock()
		if s.lost {
			from = max(from, s.ring[s.at].ID)
		}
		for i, got := 0, 0; i < len(s.ring) && got < n; i++ {
			e := s.ring[(s.at+len(s.ring)-1-i)%len(s.ring)]
			if f.Match(e) {
				out = append(out, e)
				got++
			}
		}
		s.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b *event.Event) int { return cmp.Compare(a.ID, b.ID) })
	if i, _ := slices.BinarySearchFunc(out, from, func(e *event.Event, id uint64) int { return cmp.Compare(e.ID, id) }); i > 0 && len(out)-i >= min(n, 50) {
		out = out[i:]
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

/* ---------- list of sources ---------- */

// Known is what is remembered about a source over a restart.
type Known struct {
	Host     string `json:"host"`
	Hostname string `json:"hostname,omitempty"`
	App      string `json:"app"`
	Last     int64  `json:"last"`
}

// Restore fills the list after a start.
func (h *Hub) Restore(list []Known) {
	for _, k := range list {
		s := h.source(k.Host, k.App)
		s.mu.Lock()
		if s.last < k.Last {
			s.last, s.hostname = k.Last, k.Hostname
		}
		s.mu.Unlock()
	}
}

func (h *Hub) Known() []Known {
	var out []Known
	for _, s := range h.all() {
		s.mu.Lock()
		out = append(out, Known{s.host, s.hostname, s.app, s.last})
		s.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b Known) int { return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.App, b.App)) })
	return out
}

// Forget removes sources that have been silent since the given time.
func (h *Hub) Forget(before int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, s := range h.sources {
		s.mu.Lock()
		if s.last < before {
			h.held.Add(-int64(len(s.ring)))
			for _, e := range s.ring {
				h.bytes.Add(-weight(e))
			}
			delete(h.sources, k)
		}
		s.mu.Unlock()
	}
}

// resize gives the ring another length. The newest events stay, the oldest one comes first.
func (s *source) resize(size int, h *Hub) {
	ring := slices.Concat(s.ring[s.at:], s.ring[:s.at])
	if cut := len(ring) - size; cut > 0 {
		for _, e := range ring[:cut] {
			h.bytes.Add(-weight(e))
		}
		h.held.Add(-int64(cut))
		ring, s.lost = slices.Clone(ring[cut:]), true
	}
	s.ring, s.at, s.limit = ring, 0, size
}

// room finds out how many events an application may keep, so that all of them together have enough memory.
func (h *Hub) room() int {
	n := h.size.Load()
	if b := h.bytes.Load(); b > ringBytes {
		n = max(ringLeast, n*3/4)
	} else if b < ringBytes/2 && n < ringSize {
		n = min(ringSize, n+n/4+1)
	}
	h.size.Store(n)
	return int(n)
}

// Tick must be called once per second. extra is JSON that is added to the message, for example `"r":5`.
func (h *Hub) Tick(now time.Time, extra string) {
	b := append([]byte(`{"t":`), strconv.FormatInt(now.UnixMilli(), 10)...)
	b = append(b, ',')
	b = append(append(b, extra...), `,"s":[`...)
	first, size := true, h.room()
	for _, s := range h.all() {
		s.mu.Lock()
		copy(s.n[:], s.n[1:])
		copy(s.e[:], s.e[1:])
		s.n[Seconds-1], s.e[Seconds-1] = s.now, s.bad
		n, e := s.now, s.bad
		s.now, s.bad = 0, 0
		if s.limit < size || s.limit > size && (size < ringSize || now.UnixMilli()-s.last > 10*60*1000) {
			s.resize(size, h)
		}
		s.mu.Unlock()
		if n == 0 {
			continue
		}
		if !first {
			b = append(b, ',')
		}
		first = false
		b = AppendString(append(b, '['), s.host)
		b = AppendString(append(b, ','), s.app)
		b = strconv.AppendUint(append(b, ','), uint64(n), 10)
		b = strconv.AppendUint(append(b, ','), uint64(e), 10)
		b = append(b, ']')
	}
	b = append(b, "]}"...)
	for _, s := range *h.subs.Load() {
		select {
		case s.Ticks <- b:
		default: // a slow browser misses one second of the small charts
		}
	}
}

// Sources is the full list with the last 60 seconds of every source, as JSON. Whoever was silent has only the name and the last time.
func (h *Hub) Sources() []byte {
	b := []byte{'['}
	for i, s := range h.all() {
		if i > 0 {
			b = append(b, ',')
		}
		s.mu.Lock()
		b = AppendString(append(b, '['), s.host)
		b = AppendString(append(b, ','), s.app)
		b = strconv.AppendInt(append(b, ','), s.last, 10)
		for _, v := range [][Seconds]uint32{s.n, s.e} {
			if s.n == [Seconds]uint32{} {
				break
			}
			b = append(b, ",["...)
			for j, x := range v {
				if j > 0 {
					b = append(b, ',')
				}
				b = strconv.AppendUint(b, uint64(x), 10)
			}
			b = append(b, ']')
		}
		b = append(b, ']')
		s.mu.Unlock()
	}
	return append(b, ']')
}

/* ---------- JSON ---------- */

// AppendEvent writes one event as [id, ts, host, app, level, facility, logger, body, msg, recv, error].
func AppendEvent(b []byte, e *event.Event) []byte {
	b = strconv.AppendUint(append(b, '['), e.ID, 10)
	b = strconv.AppendInt(append(b, ','), e.TS, 10)
	b = AppendString(append(b, ','), e.Host)
	b = AppendString(append(b, ','), e.App)
	b = strconv.AppendUint(append(b, ','), uint64(e.Level), 10)
	b = strconv.AppendUint(append(b, ','), uint64(e.Facility), 10)
	b = AppendString(append(b, ','), e.Logger)
	b = strconv.AppendUint(append(b, ','), uint64(e.Body), 10)
	b = AppendString(append(b, ','), e.Msg)
	b = strconv.AppendInt(append(b, ','), e.Recv, 10)
	if e.Fault == 0 {
		return append(b, `,""]`...)
	}
	return fmt.Appendf(b, `,"%016x"]`, e.Fault)
}

const hexDigits = "0123456789abcdef"

// AppendString writes s as a JSON string. Bytes that are not UTF-8 become the replacement character.
func AppendString(b []byte, s string) []byte {
	b = append(b, '"')
	from := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' && c < utf8.RuneSelf {
			i++
			continue
		}
		if c >= utf8.RuneSelf {
			r, w := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && w == 1 {
				b = append(append(b, s[from:i]...), `\ufffd`...)
				i++
				from = i
				continue
			}
			i += w
			continue
		}
		b = append(b, s[from:i]...)
		switch c {
		case '"', '\\':
			b = append(b, '\\', c)
		case '\n':
			b = append(b, '\\', 'n')
		case '\t':
			b = append(b, '\\', 't')
		case '\r':
			b = append(b, '\\', 'r')
		default:
			b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&15])
		}
		i++
		from = i
	}
	return append(append(b, s[from:]...), '"')
}
