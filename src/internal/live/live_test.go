package live

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"logd/internal/event"
	"logd/internal/filter"
)

func ev(id uint64, host, app string, lv event.Level, msg string) *event.Event {
	return &event.Event{ID: id, Host: host, App: app, Level: lv, Facility: 21, Msg: msg, TS: 1, Recv: 2}
}

func (s *Sub) waits() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.buf) }

// Everything that is published while somebody opens the page must arrive exactly once.
func TestNothingLostNothingTwice(t *testing.T) {
	h := New()
	const total = 40000
	var wg sync.WaitGroup
	var mu sync.Mutex
	next := uint64(0)
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range total / 4 / 10 {
				var b []*event.Event
				mu.Lock()
				for range 10 {
					next++
					b = append(b, ev(next, "h", fmt.Sprint("app", w), event.Info, "x"))
				}
				mu.Unlock()
				h.Publish(b)
				for _, s := range *h.subs.Load() { // a busy machine must not make the watcher lose events
					for s.waits() > waiting/2 {
						time.Sleep(50 * time.Microsecond)
					}
				}
				time.Sleep(10 * time.Microsecond)
			}
		}()
	}
	time.Sleep(3 * time.Millisecond)
	f := filter.Filter{}
	f.Prepare()
	s, first := h.Watch(f, 100000, false)
	seen := map[uint64]int{}
	low := uint64(1 << 62)
	for _, e := range first {
		seen[e.ID]++
		low = min(low, e.ID)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for stop := false; !stop; {
		select {
		case <-done:
			stop = true
		case <-time.After(200 * time.Microsecond):
		}
		evs, lost := s.Take(nil)
		if lost > 0 {
			t.Fatal("lost", lost)
		}
		for _, e := range evs {
			seen[e.ID]++
		}
	}
	// the rings keep 500 events per application, so everything after the oldest complete point must be there
	from := uint64(0)
	for id := uint64(total); id > 0; id-- {
		if seen[id] == 0 {
			from = id
			break
		}
	}
	if from > low+2500 {
		t.Errorf("event %d is missing, the first screen started at %d", from, low)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("event %d came %d times", id, n)
		}
	}
	h.Leave(s)
	if h.Watchers() != 0 {
		t.Error("still watching")
	}
}

func TestSlowWatcher(t *testing.T) {
	h := New()
	f := filter.Filter{}
	f.Prepare()
	s, _ := h.Watch(f, 10, false)
	for i := range 5000 {
		h.Publish([]*event.Event{ev(uint64(i+1), "h", "a", event.Info, "x")})
	}
	evs, lost := s.Take(nil)
	if len(evs) != waiting || lost != 5000-waiting || evs[len(evs)-1].ID != 5000 {
		t.Errorf("got %d, lost %d", len(evs), lost)
	}
}

func TestLastEvents(t *testing.T) {
	h := New()
	for i := range 1200 {
		h.Publish([]*event.Event{ev(uint64(i+1), "h", "busy", event.Info, "x")})
	}
	h.Publish([]*event.Event{ev(5, "h", "calm", event.Error, "old")})
	f := filter.Filter{}
	f.Prepare()
	_, first := h.Watch(f, 100, false)
	if len(first) != 100 || first[99].ID != 1200 || first[0].ID != 1101 {
		t.Errorf("%d events, %d..%d", len(first), first[0].ID, first[len(first)-1].ID)
	}
	calm := filter.Filter{Sources: map[[2]string]bool{{"h", "calm"}: true}}
	calm.Prepare()
	if _, first = h.Watch(calm, 100, false); len(first) != 1 || first[0].Msg != "old" {
		t.Error("a calm application must keep its last lines")
	}
}

// Very many applications share the memory: each keeps fewer events, and more again when there is room.
func TestManySources(t *testing.T) {
	h := New()
	big := strings.Repeat("x", 100<<10)
	id := uint64(0)
	now := time.Now()
	publish := func(apps, each int) {
		for a := range apps {
			for range each {
				id++
				h.Publish([]*event.Event{{ID: id, Recv: now.UnixMilli(), Host: "h", App: fmt.Sprint(a), Msg: big}})
			}
			if a%50 == 0 { // a second in real life
				now = now.Add(time.Second)
				h.Tick(now, "")
			}
		}
	}
	check := func() {
		t.Helper()
		n, bytes := 0, int64(0)
		for _, s := range h.all() {
			for i := range s.ring {
				e := s.ring[(s.at+i)%len(s.ring)]
				if bytes += weight(e); i > 0 && e.ID <= s.ring[(s.at+i-1)%len(s.ring)].ID {
					t.Fatalf("%s: the order is wrong at %d", s.app, i)
				}
			}
			n += len(s.ring)
		}
		if n != int(h.held.Load()) || bytes != h.bytes.Load() {
			t.Fatalf("counted %d events with %d bytes, but %d with %d are there", h.held.Load(), h.bytes.Load(), n, bytes)
		}
	}
	publish(400, 60) // 2.4 GB
	check()
	for range 20 {
		now = now.Add(time.Second)
		h.Tick(now, "")
	}
	if b := h.bytes.Load(); b > ringBytes || b < ringBytes/4 {
		t.Errorf("%d MB in memory", b>>20)
	}
	check()
	f := filter.Filter{Sources: map[[2]string]bool{{"h", "7"}: true}}
	f.Prepare()
	s, first := h.Watch(f, 1000, false)
	h.Leave(s)
	if len(first) < ringLeast || len(first) > 60 {
		t.Errorf("%d events", len(first))
	}
	big = "small again"
	now = now.Add(time.Minute)
	publish(1, 1)
	h.Forget(now.Add(-30 * time.Second).UnixMilli()) // all others
	for range 40 {
		now = now.Add(time.Second)
		h.Tick(now, "")
	}
	check()
	publish(1, 2000)
	check()
	if n := len(h.source("h", "0").ring); n < ringSize {
		t.Errorf("only %d events, although there is room", n)
	}
}

func TestJSON(t *testing.T) {
	e := ev(1<<52, "10.0.0.1", `a"b\`, event.Warn, "tab\t line\nქართული \x01 \xff\xfe end\\")
	var got []any
	if err := json.Unmarshal(AppendEvent(nil, e), &got); err != nil {
		t.Fatal(err)
	}
	if got[3] != `a"b\` || got[8] != "tab\t line\nქართული \x01 \ufffd\ufffd end\\" || got[0].(float64) != 1<<52 {
		t.Errorf("%#v", got)
	}
	h := New()
	h.Publish([]*event.Event{e, ev(2, "10.0.0.2", "", event.Error, "a\nb")})
	f := filter.Filter{}
	f.Prepare()
	s, _ := h.Watch(f, 1, true)
	h.Tick(time.UnixMilli(5000), `"r":3`)
	var tick struct {
		T int64
		R int
		S [][]any
	}
	if err := json.Unmarshal(<-s.Ticks, &tick); err != nil || tick.T != 5000 || tick.R != 3 || len(tick.S) != 2 {
		t.Errorf("%v %+v", err, tick)
	}
	var src [][]any
	if err := json.Unmarshal(h.Sources(), &src); err != nil || len(src) != 2 || len(src[0][3].([]any)) != Seconds {
		t.Errorf("%v %v", err, src)
	}
	for range Seconds {
		h.Tick(time.UnixMilli(6000), "")
	}
	if err := json.Unmarshal(h.Sources(), &src); err != nil || len(src) != 2 || len(src[0]) != 3 {
		t.Errorf("silent: %v %v", err, src)
	}
	if k := h.Known(); len(k) != 2 || k[1].App != "" || k[1].Last != 2 {
		t.Errorf("%+v", k)
	}
	h2 := New()
	h2.Restore(h.Known())
	if len(h2.Known()) != 2 {
		t.Error("restore")
	}
	h2.Forget(3)
	if len(h2.Known()) != 0 {
		t.Error("forget")
	}
}

func BenchmarkPublish(b *testing.B) {
	h := New()
	for range 5 {
		f := filter.Filter{Text: "requestid"}
		f.Prepare()
		h.Watch(f, 1, false)
	}
	evs := make([]*event.Event, 100)
	for i := range evs {
		evs[i] = ev(uint64(i), "h", "a", event.Info, "2026-12-28 21:50:12,123 INFO  [org.jboss.as.ejb3.Payment] (default task-12) request accepted id=8b9b1d64-6828-8d78 user=nika")
	}
	b.ResetTimer()
	for range b.N {
		h.Publish(evs)
	}
}
