package watch

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"logd/internal/event"
	"logd/internal/fault"
	"logd/internal/live"
	"logd/internal/store"
)

// model is a simulated source. logs says how many logs it sends in a minute, errors how many of them are errors.
type model struct {
	Key
	logs, errors func(r *rand.Rand, t time.Time) int

	last  int64
	mins  []int32 // errors of every minute since the start
	seen  []bool  // logs in that minute
	total int64
}

func poisson(r *rand.Rand, mean float64) int {
	if mean > 50 {
		return max(0, int(math.Round(mean+math.Sqrt(mean)*r.NormFloat64())))
	}
	n, p, l := 0, 1.0, math.Exp(-mean)
	for {
		if p *= r.Float64(); p <= l {
			return n
		}
		n++
	}
}

func daily(t time.Time) float64 { // much more in the daytime
	h := float64(t.Hour()) + float64(t.Minute())/60
	return 0.25 + 1.5*math.Exp(-(h-14)*(h-14)/18)
}

type sim struct {
	*testing.T
	start, now time.Time
	list       []*model
	set        Settings
	watch      map[string]string
	health     Health
	disks      []Disk
	groups     map[string]int
	forget     int64 // sources that are silent since then are not known any more, unix ms
	engine     *Engine
	changes    []Change
}

func newSim(t *testing.T, list ...*model) *sim {
	loc := time.FixedZone("", 4*3600)
	s := &sim{T: t, start: time.Date(2026, 11, 2, 0, 0, 0, 0, loc), list: list, set: Default(), watch: map[string]string{}, health: Health{Database: true}}
	s.now = s.start
	s.engine = NewEngine(s.world(), s.now)
	return s
}

func (s *sim) world() World {
	g := &fault.Group{ID: 5, Text: []string{"", "failed", ""}}
	return World{
		Settings: func() Settings { return s.set },
		Watch:    func(h string) string { return s.watch[h] },
		Groups:   func() map[string]int { return s.groups },
		Recent: func(now time.Time) (out []fault.Burst) {
			for _, m := range s.list {
				n := 0
				for i := max(0, len(m.mins)-fault.Minutes); i < len(m.mins); i++ {
					n += int(m.mins[i])
				}
				if n > 0 {
					out = append(out, fault.Burst{Host: m.Host, App: m.App, N: n, By: map[fault.ID]int{5: n}, Total: m.total})
				}
			}
			return out
		},
		Sources: func() (out []live.Known) {
			for _, m := range s.list {
				if m.last > s.forget {
					out = append(out, live.Known{Host: m.Host, App: m.App, Last: m.last})
				}
			}
			return out
		},
		Fresh:  func() []*fault.Group { return nil },
		Get:    func(id fault.ID) *fault.Group { return g },
		Quiet:  func(fault.ID, string, string, int64) bool { return false },
		Since:  func() time.Time { return s.start },
		Disks:  func(context.Context) ([]Disk, error) { return s.disks, nil },
		Health: func() Health { return s.health },
		History: func(_ context.Context, now time.Time) (windows []store.ErrorWindow, gaps []store.SourceGaps, err error) {
			if !s.health.Database {
				return nil, nil, nil
			}
			from := max(0, int(now.Sub(s.start).Minutes())-7*24*60)
			for at := from / 5 * 5; at < int(now.Sub(s.start).Minutes()); at += 5 {
				for _, m := range s.list {
					n := 0
					for i := at; i < at+5 && i < len(m.mins); i++ {
						n += int(m.mins[i])
					}
					if n > 0 {
						windows = append(windows, store.ErrorWindow{Host: m.Host, App: m.App, At: s.start.Unix() + int64(at)*60, N: n})
					}
				}
			}
			base := s.start.Unix() / 60
			find := func(host, app string, whole bool, l ...*model) {
				g := store.SourceGaps{Host: host, App: app, Whole: whole}
				before := int64(-1)
				for i := from; i < int(now.Sub(s.start).Minutes()); i++ {
					on := false
					for _, m := range l {
						on = on || i < len(m.seen) && m.seen[i]
					}
					if !on {
						continue
					}
					if at := base + int64(i); before < 0 {
						g.First = at * 60
						before = at
					} else {
						g.Gaps = append(g.Gaps, [2]int64{at - before, at})
						before = at
					}
				}
				if before < 0 {
					return
				}
				for i := range g.Gaps { // the longest first
					for j := i + 1; j < len(g.Gaps) && i < 8; j++ {
						if g.Gaps[j][0] > g.Gaps[i][0] {
							g.Gaps[i], g.Gaps[j] = g.Gaps[j], g.Gaps[i]
						}
					}
				}
				g.Gaps = g.Gaps[:min(8, len(g.Gaps))]
				gaps = append(gaps, g)
			}
			hosts := map[string][]*model{}
			for _, m := range s.list {
				hosts[m.Host] = append(hosts[m.Host], m)
				find(m.Host, m.App, false, m)
			}
			for h, l := range hosts {
				find(h, "", true, l...)
			}
			return windows, gaps, nil
		},
	}
}

// run lets the time go by. off: nothing arrives from these servers.
func (s *sim) run(r *rand.Rand, d time.Duration, more func(m *model, t time.Time) (extra int, off bool)) (news []Change) {
	for end := s.now.Add(d); s.now.Before(end); s.now = s.now.Add(time.Minute) {
		for _, m := range s.list {
			n, e := m.logs(r, s.now), 0
			if n > 0 && m.errors != nil {
				e = m.errors(r, s.now)
			}
			if more != nil {
				extra, off := more(m, s.now)
				if e += extra; off {
					n, e = 0, 0
				}
			}
			m.mins, m.seen = append(m.mins, int32(e)), append(m.seen, n > 0 || e > 0)
			m.total += int64(e)
			if n > 0 || e > 0 {
				m.last = s.now.UnixMilli() + 30000
			}
		}
		for _, sec := range []int{35, 55} { // twice a minute is enough here
			c := s.engine.Look(context.Background(), s.now.Add(time.Duration(sec)*time.Second))
			news = append(news, c...)
		}
	}
	s.changes = append(s.changes, news...)
	return news
}

func rate(perDay float64, f func(time.Time) float64) func(*rand.Rand, time.Time) int {
	return func(r *rand.Rand, t time.Time) int {
		x := perDay / 1440
		if f != nil {
			x *= f(t)
		}
		return poisson(r, x)
	}
}

func every(n int) func(*rand.Rand, time.Time) int {
	return func(_ *rand.Rand, t time.Time) int { return boolInt(t.Minute()%n == 0) }
}

func office(t time.Time) float64 {
	if d := t.Weekday(); d == time.Saturday || d == time.Sunday || t.Hour() < 9 || t.Hour() >= 18 {
		return 0
	}
	return 1
}

func between(a, b string) func(time.Time) float64 {
	return func(t time.Time) float64 {
		if c := t.Format("15:04"); c >= a && c < b {
			return 1
		}
		return 0
	}
}

func usualWorld() []*model {
	busy := rate(200000, daily)
	return []*model{
		{Key: Key{"web-1", "shop"}, logs: busy, errors: rate(3000, daily)},
		{Key: Key{"web-2", "shop"}, logs: busy, errors: rate(3000, daily)},
		{Key: Key{"web-1", "nginx"}, logs: busy, errors: rate(400, daily)},
		{Key: Key{"db-1", "postgres"}, logs: busy, errors: rate(5, nil)},
		{Key: Key{"db-1", "sshd"}, logs: rate(30, nil), errors: rate(3, nil)},
		{Key: Key{"batch-1", "night"}, logs: rate(100000, between("02:00", "02:20")), errors: rate(1440*40, between("02:00", "02:20"))},
		{Key: Key{"batch-1", "cron"}, logs: every(10)},
		{Key: Key{"noisy-1", "legacy"}, logs: busy, errors: func(r *rand.Rand, t time.Time) int { return int(100 * daily(t) * math.Exp(r.NormFloat64()/3)) }},
		{Key: Key{"office-1", "crm"}, logs: rate(1440*20, office), errors: rate(1440/4, office)},
		{Key: Key{"switch-1", "cisco"}, logs: rate(3, nil), errors: rate(1, nil)},
		{Key: Key{"timer-1", "backup"}, logs: every(60)},
		{Key: Key{"slow-1", "app"}, logs: rate(1440/3, nil)}, // about every three minutes, at random
	}
}

// Four weeks without any problem. Every alert is a false one, unless something really comes for the first time.
func TestQuietWeeks(t *testing.T) {
	rounds := 1
	if os.Getenv("LONG") != "" {
		rounds = 40
	}
	sum := map[string]int{}
	for seed := range rounds {
		s := newSim(t, usualWorld()...)
		r := rand.New(rand.NewPCG(uint64(seed), 7))
		s.run(r, 28*24*time.Hour, nil)
		for _, c := range s.changes {
			if !c.Over {
				at := time.UnixMilli(c.Alert.Start).In(s.start.Location())
				day := int(at.Sub(s.start).Hours() / 24)
				sum[fmt.Sprintf("%s %s", c.Alert.Kind, c.Alert.App+"@"+c.Alert.Host)]++
				if os.Getenv("SHOW") != "" {
					t.Logf("day %d %s: %s %s@%s: %s", day, at.Format("Mon 15:04"), c.Alert.Kind, c.Alert.App, c.Alert.Host, c.Alert.Text)
				}
				if day >= 3 && !strings.Contains(c.Alert.App+c.Alert.Host, "office") {
					t.Errorf("day %d %s: %s %s@%s: %s", day, at.Format("Mon 15:04"), c.Alert.Kind, c.Alert.App, c.Alert.Host, c.Alert.Text)
				}
			}
		}
	}
	t.Logf("%d times four weeks, alerts: %v", rounds, sum)
}

// shorter worlds make the other tests fast
func small() []*model {
	busy := rate(200000, daily)
	return []*model{
		{Key: Key{"web-1", "shop"}, logs: busy, errors: rate(3000, daily)},
		{Key: Key{"web-2", "shop"}, logs: busy, errors: rate(3000, daily)},
		{Key: Key{"web-3", "shop"}, logs: busy, errors: rate(3000, daily)},
		{Key: Key{"web-1", "nginx"}, logs: busy, errors: rate(400, daily)},
		{Key: Key{"db-1", "postgres"}, logs: busy, errors: rate(5, nil)},
		{Key: Key{"cron-1", "cron"}, logs: every(10)},
	}
}

func names(l []Change) (out []string) {
	for _, c := range l {
		s := c.Alert.Kind + " " + c.Alert.App + "@" + c.Alert.Host + c.Alert.About
		if c.Over {
			s = "over " + s
		}
		if c.Quiet {
			s = "quiet " + s
		}
		out = append(out, s)
	}
	return out
}

func (s *sim) want(what string, news []Change, want ...string) {
	s.Helper()
	got := names(news)
	if len(want) > 2 && strings.HasPrefix(want[0], "any order") {
		want = want[1:]
		slices.Sort(got)
		slices.Sort(want)
	}
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		s.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func absolute(d time.Duration) time.Duration { return max(d, -d) }

func TestIncidents(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 1))
	s := newSim(t, small()...)
	const h = time.Hour
	s.want("the first four days", s.run(r, 4*24*h+10*h, nil))
	storm := func(host, app string, perMinute int, from, to time.Duration) func(*model, time.Time) (int, bool) {
		at := s.now
		return func(m *model, now time.Time) (int, bool) {
			if d := now.Sub(at); (host == "" || m.Host == host) && m.App == app && d >= from && d < to {
				return poisson(r, float64(perMinute)), false
			}
			return 0, false
		}
	}
	down := func(hosts string, from, to time.Duration) func(*model, time.Time) (int, bool) {
		at := s.now
		return func(m *model, now time.Time) (int, bool) {
			d := now.Sub(at)
			return 0, d >= from && d < to && (hosts == "" || strings.Contains(hosts, m.Host) || strings.Contains(hosts, m.App+"@"))
		}
	}

	news := s.run(r, 2*h, storm("web-1", "shop", 60, h/2, h))
	s.want("ten times more errors for half an hour", news, "errors shop@web-1", "over errors shop@web-1")
	if len(news) == 2 {
		a, b := news[0].Alert, news[1].Alert
		if late := s.now.Add(-2*h+h/2).UnixMilli() - a.Start; a.Peak < 40 || late < -3*60000 || late > 5*60000 {
			t.Errorf("found with %d errors, begins %d s before the storm", a.Peak, late/1000)
		}
		if b.N < 1700 || b.N > 2100 || b.Peak < 250 || b.Peak > 400 || b.Usual < 10 || b.Usual > 40 || time.Duration(b.End-b.Start)*time.Millisecond > 50*time.Minute || b.Title != "failed" {
			t.Errorf("%+v, %v long", b, time.Duration(b.End-b.Start)*time.Millisecond)
		}
	}
	news = s.run(r, h, storm("db-1", "postgres", 8, 0, 4*time.Minute))
	s.want("a few errors where there are usually none", news, "errors postgres@db-1", "over errors postgres@db-1")
	if len(news) == 2 && news[1].Alert.N < int64(news[1].Alert.Peak) { // at the end this application has no errors at all
		t.Errorf("%d errors, but %d of them in five minutes", news[1].Alert.N, news[1].Alert.Peak)
	}
	s.want("three errors", s.run(r, h, storm("db-1", "postgres", 3, 0, time.Minute)))
	s.want("a storm on all servers", s.run(r, h, storm("", "shop", 60, 0, 10*time.Minute)), "any order", "errors shop@web-1", "errors shop@web-2", "errors shop@web-3", "over errors shop@web-1", "over errors shop@web-2", "over errors shop@web-3")
	news = s.run(r, h, storm("", "nginx", 60, 0, 10*time.Minute))
	s.want("the same with one server", news, "errors nginx@web-1", "over errors nginx@web-1")

	s.want("a server dies", s.run(r, 2*h, down("db-1", 0, h)), "silent @db-1", "over silent @db-1")
	s.want("one that sends every ten minutes", s.run(r, 2*h, down("cron-1", 0, h)), "silent @cron-1", "over silent @cron-1")
	s.want("ten minutes for updates", s.run(r, h, down("db-1", 0, 10*time.Minute)))
	s.want("one application stops", s.run(r, 2*h, down("nginx@", 0, h)), "silent nginx@web-1", "over silent nginx@web-1")
	news = s.run(r, 2*h, down("", 0, h))
	s.want("the network is off", news, "silent @", "over silent @")
	if len(news) > 0 && (len(news[0].Alert.Hosts) < 4 || len(news[1].Alert.Hosts) != 5) {
		t.Error(news[0].Alert.Hosts, news[0].Alert.Text)
	}
	s.want("the network is back for all but one", s.run(r, 3*h, func(m *model, now time.Time) (int, bool) {
		return 0, now.Before(s.start.Add(s.now.Sub(s.start).Truncate(24*h))) || m.Host == "db-1"
	}), "silent @db-1")
	s.want("it is back", s.run(r, h, nil), "over silent @db-1")

	s.health.Database = false
	s.want("the database restarts", s.run(r, time.Minute, nil))
	s.health.Database = true
	s.want("and is back", s.run(r, h, nil))
	s.health.Database = false
	off := s.now
	news = s.run(r, h, nil)
	s.want("the database is off", news, "system @database")
	if len(news) > 0 && absolute(time.UnixMilli(news[0].Alert.Start).Sub(off)) > time.Minute { // people want to know when it went off, not when that became an alert
		t.Error("it begins", time.UnixMilli(news[0].Alert.Start).Sub(off), "after the database went off")
	}
	s.health.Queue = 60
	s.want("for a long time", s.run(r, h, nil), "system @queue")
	s.health = Health{Database: true, Queue: 45}
	s.want("it is back", s.run(r, 5*time.Minute, nil), "over system @database")
	s.health.Queue = 3
	s.want("the queue is empty", s.run(r, 5*time.Minute, nil), "over system @queue")
	s.health.Lost = 100
	s.want("logs are lost", s.run(r, 5*time.Minute, nil), "system @lost")
	s.health.Lost = 200
	news = s.run(r, h, nil)
	s.want("more logs are lost", news, "over system @lost")
	if len(news) > 0 && news[0].Alert.N != 200 {
		t.Error(news[0].Alert.N, "logs were lost")
	}
	for _, x := range []struct {
		free int64
		want []string
	}{{11, nil}, {9, []string{"disk @default"}}, {8, nil}, {11, nil}, {13, []string{"over disk @default"}}, {11, nil}} {
		s.disks = []Disk{{"default", 1000e9, x.free * 10e9}}
		s.want(fmt.Sprint("disk ", x.free), s.run(r, 5*time.Minute, nil), x.want...)
	}

	// what goes on for a day is usual, and comes back only if it becomes worse
	s.want("three days with many errors", s.run(r, 72*h, storm("db-1", "postgres", 30, 0, 72*h)), "errors postgres@db-1", "over errors postgres@db-1")
	if n := len(s.changes); !s.changes[n-1].Alert.Stays {
		t.Error("it is not over, it stays")
	}
	s.want("ten times worse", s.run(r, h, storm("db-1", "postgres", 300, 0, h)), "errors postgres@db-1")
	s.want("and better", s.run(r, h, nil), "over errors postgres@db-1")
}

// The same problem on the next day is a problem again. A new job with errors every night is usual after two nights.
func TestAgain(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	s := newSim(t, small()...)
	const h = time.Hour
	s.run(r, 5*24*h, nil)
	at := s.now
	news := s.run(r, 4*24*h, func(m *model, now time.Time) (int, bool) {
		d := now.Sub(at)
		if m.App == "postgres" && (d >= 14*h && d < 17*h || d >= 24*h+9*h && d < 24*h+11*h) {
			return poisson(r, 40), false
		}
		if x := (d % (24 * h)); m.App == "nginx" && x >= 2*h && x < 2*h+20*time.Minute {
			return poisson(r, 40), false
		}
		return 0, false
	})
	s.want("twice, and every night", news, "errors nginx@web-1", "over errors nginx@web-1", "errors postgres@db-1", "over errors postgres@db-1",
		"errors nginx@web-1", "over errors nginx@web-1", "errors postgres@db-1", "over errors postgres@db-1")
}

// logd is updated in the middle of everything.
func TestRestart(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 3))
	s := newSim(t, small()...)
	const h = time.Hour
	s.run(r, 3*24*h, nil)
	at := s.now
	more := func(m *model, now time.Time) (int, bool) {
		if d := now.Sub(at); m.App == "postgres" && d < 3*h {
			return poisson(r, 40), false
		}
		return 0, m.Host == "web-3" && now.Before(at.Add(5*h))
	}
	s.want("before", s.run(r, h, more), "errors postgres@db-1", "silent @web-3")
	restart := func(off time.Duration) {
		b, err := s.engine.Dump(s.now)
		if err != nil {
			t.Fatal(err)
		}
		for range int(off / time.Minute) {
			for _, m := range s.list {
				m.mins, m.seen = append(m.mins, 0), append(m.seen, false)
			}
			s.now = s.now.Add(time.Minute)
		}
		s.engine = NewEngine(s.world(), s.now)
		if err := s.engine.Load(b); err != nil {
			t.Fatal(err)
		}
	}
	restart(time.Minute)
	s.want("after a restart", s.run(r, h, more))
	restart(h)
	s.want("after an hour", s.run(r, 3*h, more), "over errors postgres@db-1", "over silent @web-3")
	s.want("later", s.run(r, 2*h, more))
	if open, past := s.engine.List(); len(open) != 0 || len(past) != 2 || past[0].No != 2 || past[1].N < 6000 {
		t.Error(open, past)
	}
}

// Nobody is told that logs come again when that is not true.
func TestGone(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 5))
	s := newSim(t, small()...)
	const h = time.Hour
	s.run(r, 3*24*h, nil)
	at := s.now
	dead := func(m *model, now time.Time) (int, bool) {
		return 0, m.Host == "db-1" || m.App == "nginx" && now.Sub(at) >= h && now.Sub(at) < 6*h || m.Host == "web-1" && now.Sub(at) >= 3*h && now.Sub(at) < 5*h
	}
	s.want("a server dies", s.run(r, h, dead), "silent @db-1")
	s.want("an application stops", s.run(r, 2*h, dead), "silent nginx@web-1")
	s.want("then its whole server", s.run(r, 2*h, dead), "quiet over silent nginx@web-1", "silent @web-1")
	s.want("the server is back, the application not", s.run(r, h, dead), "over silent @web-1", "silent nginx@web-1")
	s.want("all is well but one", s.run(r, h, dead), "over silent nginx@web-1")
	s.want("after ten days it is still off", s.run(r, 10*24*h, dead))
	if open, _ := s.engine.List(); len(open) != 1 || open[0].Host != "db-1" || open[0].Text.A[0] != int64(10*24+7) {
		t.Error(open)
	}
	s.forget = at.Add(h).UnixMilli()
	s.want("nobody knows it any more", s.run(r, h, dead), "quiet over silent @db-1")

	s.forget, at = 0, s.now
	down := func(m *model, now time.Time) (int, bool) { return 0, m.Host == "web-2" }
	s.want("another one", s.run(r, h, down), "silent @web-2")
	s.watch["web-2"] = "600"
	s.want("it may be silent for ten hours", s.run(r, 8*h, down), "quiet over silent @web-2")
	s.want("but not longer", s.run(r, 2*h, down), "silent @web-2")
}

func TestSettings(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 4))
	s := newSim(t, small()...)
	const h = time.Hour
	s.watch["cron-1"] = "off"
	s.watch["db-1"] = "120"
	s.set.Silent.Skip = []Key{{"web-1", "nginx"}, {"web-2", ""}}
	s.run(r, 3*24*h, nil)
	at := s.now
	news := s.run(r, 3*h, func(m *model, now time.Time) (int, bool) {
		return 0, now.Sub(at) < 100*time.Minute && (m.Host != "web-1" || m.App == "nginx") && m.Host != "web-3"
	})
	s.want("nobody wants to know", news)
	at = s.now
	s.want("two hours", s.run(r, 4*h, func(m *model, now time.Time) (int, bool) { return 0, now.Sub(at) < 3*h && m.Host == "db-1" }), "silent @db-1", "over silent @db-1")
	d := s.changes[0].Alert
	if d.Start < at.Add(-time.Minute).UnixMilli() || d.Start > at.Add(time.Minute).UnixMilli() {
		t.Error("begins at", time.UnixMilli(d.Start))
	}
	storm := func(m *model, now time.Time) (int, bool) { return boolInt(m.App == "nginx") * poisson(r, 50), false }
	s.want("errors", s.run(r, h, storm), "errors nginx@web-1")
	s.set.Errors.On = false // while it goes on
	s.want("switched off", s.run(r, h, storm), "quiet over errors nginx@web-1")
	s.set = Default()
	storm = func(m *model, now time.Time) (int, bool) { return boolInt(m.App == "postgres") * poisson(r, 50), false }
	s.set.Errors.Min = 1000
	s.want("a higher limit", s.run(r, 20*time.Minute, storm))
	s.set.Errors.Min = 100
	s.want("a lower limit", s.run(r, 10*time.Minute, storm), "errors postgres@db-1")
	s.engine.Quiet = func(_ fault.ID, host, app string, _ int64) bool { return app == "postgres" }
	s.want("an exception", s.run(r, h, storm), "quiet over errors postgres@db-1")
	s.run(r, 10*time.Minute, nil)
	s.engine.Quiet = func(fault.ID, string, string, int64) bool { return false }
	silent := func(m *model, now time.Time) (int, bool) { return 0, m.Host == "web-3" }
	s.want("silent", s.run(r, h, silent), "silent @web-3")
	s.watch["web-3"] = "off"
	s.want("and that is all right", s.run(r, h, silent), "quiet over silent @web-3")
	if open, _ := s.engine.List(); len(open) != 0 {
		t.Error(open)
	}
	for _, f := range []func(*Settings){
		func(x *Settings) { x.Errors.Min = 0 }, func(x *Settings) { x.Errors.Times = 0 }, func(x *Settings) { x.Silent.Minutes = 1 }, func(x *Settings) { x.Disk.Free = 0 },
		func(x *Settings) { x.Texts = []Rule{{Name: "", Count: 1, Minutes: 1}} }, func(x *Settings) { x.Texts = []Rule{{Name: "x", Count: 0, Minutes: 1}} }, func(x *Settings) { x.Texts = []Rule{{Name: "x", Count: 1, Minutes: 100}} },
		func(x *Settings) { x.Texts = []Rule{{Name: "x", Count: 1, Minutes: 1, Query: "q=a(&re=1"}} },
	} {
		x := Default()
		if x.Check() != nil {
			t.Error("the default is wrong")
		}
		if f(&x); x.Check() == nil {
			t.Errorf("no error for %+v", x)
		}
	}
}

func TestOwnRules(t *testing.T) {
	s := newSim(t)
	now := s.now
	s.set.Texts = []Rule{{No: 1, Name: "disk", Query: "q=no+space+left", Count: 1, Minutes: 5}, {No: 2, Name: "logins", Query: "q=failed&src=h1|sshd", Count: 3, Minutes: 2}}
	look := func() []Change { return s.engine.Look(context.Background(), now) }
	send := func(host, app, text string) {
		e := &event.Event{Host: host, App: app, Msg: text, TS: now.UnixMilli(), Recv: now.UnixMilli()}
		s.engine.Take([]*event.Event{e})
	}
	s.want("the start", look())
	send("h1", "x", "write: No space left on device")
	send("h1", "sshd", "failed")
	send("h1", "sshd", "failed")
	send("h2", "sshd", "failed")
	l := look()
	s.want("a record", l, "text x@h1")
	if len(l) == 1 && (l[0].Alert.Title != "write: No space left on device" || l[0].Alert.Text.String() != "Such a record has arrived" || l[0].Alert.Name != "disk") {
		t.Errorf("%+v", l[0].Alert)
	}
	now = now.Add(time.Minute)
	send("h1", "sshd", "failed")
	s.want("three logins", look(), "text sshd@h1")
	now = now.Add(2 * time.Minute)
	s.want("no more logins", look(), "quiet over text sshd@h1")
	send("h1", "x", "write: No space left on device")
	now = now.Add(3 * time.Minute)
	s.want("it goes on", look())
	s.set.Texts = s.set.Texts[1:]
	s.want("the rule is gone", look(), "quiet over text x@h1")

	// a rule about one error, which is a part of another kind of error now (its number is 5)
	s.set.Texts = []Rule{{No: 3, Name: "one error", Query: "g=0000000000000007", Count: 1, Minutes: 1}}
	s.want("nothing yet", look())
	s.engine.Take([]*event.Event{{Host: "h1", App: "x", Msg: "failed", Fault: 6, TS: now.UnixMilli(), Recv: now.UnixMilli()}})
	s.want("another error", look())
	s.engine.Take([]*event.Event{{Host: "h1", App: "x", Msg: "failed", Fault: 5, TS: now.UnixMilli(), Recv: now.UnixMilli()}})
	s.want("this error", look(), "text x@h1")

	// a new rule counts from the moment when it is saved
	s.set.Texts = append(s.set.Texts, Rule{No: 4, Name: "new", Query: "q=just+now", Count: 1, Minutes: 1})
	s.engine.Rules()
	send("h1", "y", "it happened just now")
	s.want("the new rule", look(), "text y@h1")

	// a rule about a group of servers, also about those that get into it later
	s.groups = map[string]int{"h1": 1}
	s.set.Texts = []Rule{{No: 5, Name: "group", Query: "src=%401&q=smoke", Count: 1, Minutes: 1}}
	s.want("the old rules are gone", look(), "quiet over text x@h1", "quiet over text y@h1")
	send("h2", "x", "smoke")
	s.want("not in the group", look())
	s.groups = map[string]int{"h1": 1, "h2": 1}
	send("h2", "x", "smoke")
	s.want("in the group now", look(), "text x@h2")
}
