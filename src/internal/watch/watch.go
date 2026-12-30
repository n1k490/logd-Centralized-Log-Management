// Package watch looks at everything that arrives and tells people when something is wrong: errors come much more often than usual,
// a server sends no logs any more, a disk is nearly full, or logd itself has a problem.
package watch

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"logd/internal/event"
	"logd/internal/fault"
	"logd/internal/live"
	"logd/internal/say"
	"logd/internal/store"
)

// Kinds of alerts.
const (
	Errors = "errors"
	Silent = "silent"
	Disks  = "disk"
	System = "system"
	New    = "new"
	Texts  = "text"
)

// Alert is one problem from its beginning to its end.
type Alert struct {
	No    int64    `json:"no"`
	Kind  string   `json:"kind"`
	About string   `json:"about,omitempty"` // which disk, or which part of logd
	Host  string   `json:"host,omitempty"`
	App   string   `json:"app,omitempty"`
	Rule  int      `json:"rule,omitempty"` // number of an own rule
	Name  string   `json:"name,omitempty"` // and its name
	Query string   `json:"query,omitempty"`
	Start int64    `json:"start"`         // unix ms
	End   int64    `json:"end,omitempty"` // 0: not over yet
	Text  say.Text `json:"text"`
	Fault fault.ID `json:"fault,omitempty"` // the error that comes most often
	Title string   `json:"title,omitempty"` // and its text; for own rules the last record
	Hosts []string `json:"hosts,omitempty"` // where it comes from, if that is more than one server
	N     int64    `json:"n,omitempty"`     // errors from the beginning
	Peak  int      `json:"peak,omitempty"`  // the most in five minutes
	Usual int      `json:"usual,omitempty"`
	Stays bool     `json:"stays,omitempty"` // it went on for so long that it is usual now

	key   string
	calm  time.Time // below the limit since then
	total int64     // of the counter at the beginning
	shown bool      // people were told about it
}

// High tells whether somebody should look at it at once.
func (a *Alert) High() bool { return a.Kind == Silent || a.Kind == Disks || a.Kind == System }

// Who says what the alert is about. name returns the name of a server by its address.
func (a *Alert) Who(name func(string) string) say.Text {
	switch {
	case a.Kind == Texts:
		return say.Text{F: "{0}", A: []any{a.Name}}
	case a.Kind == System:
		return say.Text{F: "logd"}
	case a.Kind == Disks:
		return map[string]say.Text{"queue": say.T("Disk of the queue"), "archive": say.T("Disk of the archive")}[a.About].Or(say.T("Disk of the database"))
	case a.Host == "" && a.App == "":
		return say.T("Several servers")
	case a.Host == "":
		return say.T("{0}, {1} servers", cmp.Or(a.App, "-"), len(a.Hosts))
	case a.App == "":
		return say.Text{F: "{0}", A: []any{name(a.Host)}}
	}
	return say.Text{F: "{0}, {1}", A: []any{a.App, name(a.Host)}}
}

// Change is news for people: an alert has begun or is over.
type Change struct {
	Alert Alert
	Over  bool
	Quiet bool // over, but that is no news: somebody has switched it off, or it is of a kind that simply ends
}

// Health is the state of logd itself.
type Health struct {
	Database bool // new logs can be stored
	Queue    int  // percent of its limit
	Full     bool // the queue takes nothing any more, so the senders have to wait
	Lost     int64
}

// Disk is a disk that logs are on.
type Disk struct {
	Name        string
	Total, Free int64
}

// World is what the engine looks at.
type World struct {
	Settings func() Settings
	Watch    func(host string) string // of one server: empty: as usual, "off", or minutes
	Groups   func() map[string]int    // server: its group
	Recent   func(now time.Time) []fault.Burst
	Sources  func() []live.Known
	Fresh    func() []*fault.Group
	Get      func(fault.ID) *fault.Group
	Quiet    func(id fault.ID, host, app string, ms int64) bool
	Since    func() time.Time // errors are known since then
	Disks    func(context.Context) ([]Disk, error)
	Health   func() Health
	History  func(ctx context.Context, now time.Time) (errors []store.ErrorWindow, sources []store.SourceGaps, err error) // of the last week; no sources: the database is off
}

const (
	rest      = 5 * time.Minute  // an alert about errors ends when there are few of them for so long
	accept    = 24 * time.Hour   // what goes on for so long is usual from now on
	keepPast  = 1000             // alerts that are over
	together  = time.Minute      // silent servers wait so long for others that may follow
	warmUp    = 10 * time.Minute // after the start old logs may still arrive
	downTime  = 2 * time.Minute  // a restart of the database is not an alert
	lostTime  = 10 * time.Minute
	newTime   = time.Hour // so long a new error counts as open
	maxNew    = 50
	regularly = 3 * 60 // minutes: a server that is often silent for longer is not watched
	steadily  = 10     // the same for a single application
)

// Engine finds the alerts. Look must be called every few seconds, and Take for all new events.
type Engine struct {
	World
	started time.Time

	own own // rules of the user

	mu      sync.Mutex
	next    int64
	open    map[string]*Alert
	past    []*Alert // the newest at the end
	off     []span   // when logd did not run
	history *History
	asked   time.Time         // when the history was asked for
	silent  map[Key]time.Time // sources that are over their limit, and since when
	lost    int64
	lostAt  time.Time
	downAt  time.Time
	disks   []Disk
	diskAt  time.Time
}

func NewEngine(w World, now time.Time) *Engine {
	return &Engine{World: w, started: now, open: map[string]*Alert{}, silent: map[Key]time.Time{}}
}

// Take gives the rules of the user every new event.
func (e *Engine) Take(evs []*event.Event) { e.own.take(evs) }

// Rules takes over changed rules of the user at once. Otherwise they would wait for the next look.
func (e *Engine) Rules() {
	list := e.Settings().Texts
	e.mu.Lock()
	e.own.set(list, e.Groups)
	e.mu.Unlock()
}

// Look compares everything with what is usual and returns what has changed.
func (e *Engine) Look(ctx context.Context, now time.Time) []Change {
	set := e.Settings()
	e.refresh(ctx, now)
	health := e.Health()
	var disks []Disk
	if set.Disk.On {
		disks = e.askDisks(ctx, now)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	x := &look{Engine: e, now: now, set: set, seen: map[string]bool{}}
	x.system(health)
	x.disk(disks)
	x.errors()
	x.silence(health)
	x.fresh()
	x.texts()
	for key, a := range e.open {
		if !x.seen[key] {
			on := map[string]bool{Silent: set.Silent.On && !x.skipped(a) && !x.seen[Silent+"||"] && x.back(a), Disks: set.Disk.On, System: set.System.On}[a.Kind]
			x.close(a, !on)
		}
	}
	slices.SortFunc(x.news, func(a, b Change) int { return cmp.Compare(a.Alert.No, b.Alert.No) })
	return x.news
}

// refresh reads what was usual in the last week, once an hour.
func (e *Engine) refresh(ctx context.Context, now time.Time) {
	e.mu.Lock()
	every := time.Hour
	if e.history == nil {
		every = time.Minute
	}
	due := now.Sub(e.asked) >= every
	if due {
		e.asked = now
	}
	e.mu.Unlock()
	if !due {
		return
	}
	errors, sources, err := e.History(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("alerts: what is usual could not be read: %v", err)
		}
		return
	}
	if len(sources) > 0 { // otherwise what was known before still counts
		e.mu.Lock()
		e.history = Build(errors, sources, e.off, now)
		e.mu.Unlock()
	}
}

// Again reads the history again at the next look, because the exceptions have changed.
func (e *Engine) Again() {
	e.mu.Lock()
	e.asked = time.Time{}
	e.mu.Unlock()
}

func (e *Engine) askDisks(ctx context.Context, now time.Time) []Disk {
	if now.Sub(e.diskAt) >= time.Minute { // only Look uses this
		e.diskAt = now
		if d, err := e.Disks(ctx); err == nil {
			e.disks = d
		}
	}
	return e.disks
}

// look is one look at the world.
type look struct {
	*Engine
	now  time.Time
	set  Settings
	seen map[string]bool // alerts that go on
	news []Change
}

func (x *look) begin(key string, a Alert) *Alert {
	x.next++
	a.No, a.key = x.next, key
	if a.Start == 0 {
		a.Start = x.now.UnixMilli()
	}
	p := &a
	x.open[key] = p
	x.seen[key] = true
	return p
}

// tell reports a new alert to people.
func (x *look) tell(a *Alert) {
	a.shown = true
	x.news = append(x.news, Change{Alert: *a})
}

func (x *look) close(a *Alert, quiet bool) {
	delete(x.open, a.key)
	a.End = x.now.UnixMilli()
	x.past = append(x.past, a)
	if n := len(x.past) - keepPast; n > 0 {
		x.past = slices.Delete(x.past, 0, n)
	}
	if a.shown {
		x.news = append(x.news, Change{Alert: *a, Over: true, Quiet: quiet})
	}
}

/* ---------- errors ---------- */

type errorsOf struct {
	n     int
	total int64
	by    map[fault.ID]int
	hosts map[string]int
}

func (x *look) errors() {
	if !x.set.Errors.On {
		return
	}
	now := map[Key]*errorsOf{}
	ms := x.now.UnixMilli()
	for _, b := range x.Recent(x.now) {
		by := map[fault.ID]int{}
		for id, n := range b.By {
			if g := x.Get(id); g != nil {
				id = g.ID
			}
			if x.Quiet(id, b.Host, b.App, ms) { // since a moment ago
				b.N -= n
				continue
			}
			by[id] += n
		}
		for _, k := range []Key{{b.Host, b.App}, {"", b.App}} {
			s := now[k]
			if s == nil {
				s = &errorsOf{by: map[fault.ID]int{}, hosts: map[string]int{}}
				now[k] = s
			}
			s.n += b.N
			s.total += b.Total
			if b.N > 0 {
				s.hosts[b.Host] += b.N
			}
			for id, n := range by {
				s.by[id] += n
			}
		}
	}
	keys := make([]Key, 0, len(now))
	for k := range now {
		keys = append(keys, k)
	}
	for _, a := range x.open { // also those that have no errors any more
		if k := (Key{a.Host, a.App}); a.Kind == Errors && now[k] == nil {
			now[k] = &errorsOf{}
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b Key) int { // single servers first
		return cmp.Or(cmp.Compare(boolInt(a.Host == ""), boolInt(b.Host == "")), cmp.Compare(a.App, b.App), cmp.Compare(a.Host, b.Host))
	})
	single := map[string]bool{} // applications with an alert about one server
	for _, k := range keys {
		s, key := now[k], Errors+"|"+k.Host+"|"+k.App
		a := x.open[key]
		if k.Host == "" && (single[k.App] || len(s.hosts) < 2 && a == nil) {
			continue // that would say the same again
		}
		if a == nil && k.Host != "" && x.open[Errors+"||"+k.App] != nil {
			continue
		}
		if a == nil {
			a = x.rise(k, key, s)
		} else {
			x.follow(a, s)
		}
		if a != nil && k.Host != "" {
			single[k.App] = true
		}
	}
}

// limit is the number of errors that makes an alert.
func (x *look) limit(usual int) int { return max(x.set.Errors.Min, x.set.Errors.Times*usual) }

func (x *look) rise(k Key, key string, s *errorsOf) *Alert {
	if s.n < x.set.Errors.Min || x.history == nil || x.now.Sub(x.started) < warmUp {
		return nil
	}
	usual, known := x.history.usual(k, x.now, x.alerts(k))
	limit := x.limit(usual)
	if known < time.Hour {
		return nil
	} else if known < learned {
		limit *= 2
	}
	if s.n < limit {
		return nil
	}
	a := x.begin(key, Alert{Kind: Errors, Host: k.Host, App: k.App, Start: x.now.Add(-window).UnixMilli(), Usual: usual, total: s.total - int64(s.n)})
	x.update(a, s)
	x.tell(a)
	return a
}

func (x *look) update(a *Alert, s *errorsOf) {
	a.N = max(a.N, s.total-a.total) // an application without errors in the last minutes has no total
	if s.n <= a.Peak {
		return
	}
	a.Peak = s.n
	a.Text = say.T("{0} errors in 5 minutes, usually not more than {1}", s.n, a.Usual)
	if a.Usual == 0 {
		a.Text = say.T("{0} errors in 5 minutes, usually there are none", s.n)
	}
	if s.n == 1 {
		a.Text = say.T("An error, usually there are none")
	}
	best := 0
	for id, n := range s.by {
		if n > best || n == best && id < a.Fault {
			best, a.Fault = n, id
		}
	}
	if g := x.Get(a.Fault); g != nil {
		a.Title = g.Line()
	}
	if a.Hosts = nil; a.Host == "" {
		for h := range s.hosts {
			a.Hosts = append(a.Hosts, h)
		}
		slices.SortFunc(a.Hosts, func(p, q string) int { return cmp.Or(cmp.Compare(s.hosts[q], s.hosts[p]), cmp.Compare(p, q)) })
	}
}

func (x *look) follow(a *Alert, s *errorsOf) {
	if x.now.Sub(time.UnixMilli(a.Start)) > accept {
		a.Stays = true
		x.close(a, false)
		return
	}
	if s.n < x.limit(a.Usual) && x.Quiet(a.Fault, a.Host, a.App, x.now.UnixMilli()) { // somebody has made an exception for it
		x.close(a, true)
		return
	}
	x.seen[a.key] = true
	x.update(a, s)
	if s.n >= (x.limit(a.Usual)+1)/2 {
		a.calm = time.Time{}
	} else if a.calm.IsZero() {
		a.calm = x.now
	} else if x.now.Sub(a.calm) >= rest {
		x.close(a, false)
	}
}

// alerts returns the times when a source had an alert that was not accepted as usual.
func (x *look) alerts(k Key) (out []span) {
	for _, a := range x.past {
		if a.Kind == Errors && (a.Host == k.Host || a.Host == "" || k.Host == "") && a.App == k.App && a.End-a.Start < accept.Milliseconds() {
			out = append(out, span{a.Start/1000 - 300, a.End / 1000})
		}
	}
	return out
}

/* ---------- silence ---------- */

func (x *look) silence(health Health) {
	if !x.set.Silent.On || x.history == nil {
		return
	}
	if health.Full { // nobody can send anything now, and that is the fault of this server
		x.started = x.now
	}
	hosts, apps := map[string]live.Known{}, x.Sources()
	for _, k := range apps {
		if h, ok := hosts[k.Host]; !ok || k.Last > h.Last {
			hosts[k.Host] = live.Known{Host: k.Host, Last: k.Last}
		}
	}
	since := map[Key]time.Time{} // sources that are over their limit now
	over := func(k Key, last int64, limit time.Duration) bool {
		a, at := x.open[Silent+"|"+k.Host+"|"+k.App], time.UnixMilli(last)
		if a == nil && x.open[Silent+"||"] == nil && at.Before(x.started) {
			at = x.started // while logd was off nothing could arrive
		}
		lost := a != nil && limit == 0 && last <= a.Start && !x.skipped(a) // for so long that the week has no logs of it any more
		if !lost && (limit == 0 || x.now.Sub(at) < limit) {
			return false
		}
		if since[k] = x.silent[k]; since[k].IsZero() {
			since[k] = x.now
		}
		return true
	}
	defer func() { x.silent = since }()

	var gone []live.Known // servers that are silent for too long
	watched, ripe := 0, false
	for name, h := range hosts {
		limit := x.patience(Key{name, ""}, regularly)
		if w := x.Watch(name); w == "off" || slices.Contains(x.set.Silent.Skip, Key{name, ""}) {
			limit = 0
		} else if n, err := strconv.Atoi(w); err == nil {
			limit = time.Duration(n) * time.Minute
		}
		if limit > 0 {
			watched++
		}
		if over(Key{name, ""}, h.Last, limit) {
			gone = append(gone, h)
			ripe = ripe || x.now.Sub(since[Key{name, ""}]) >= together
		}
	}
	slices.SortFunc(gone, func(a, b live.Known) int { return cmp.Compare(a.Host, b.Host) })
	if n := len(gone); ripe && n >= 3 && 5*n >= 3*watched { // one alert for all of them: probably it is the network
		a := x.open[Silent+"||"]
		if a == nil {
			first := gone[0].Last
			for _, h := range gone {
				if now := x.now.Sub(since[Key{h.Host, ""}]) < 5*together; now { // not one that is gone for days already
					first = max(first, h.Last)
				}
			}
			a = x.begin(Silent+"||", Alert{Kind: Silent, Start: first})
		}
		x.seen[a.key] = true
		a.Hosts = a.Hosts[:0:0]
		for _, h := range gone {
			a.Hosts = append(a.Hosts, h.Host)
		}
		a.Text = say.T("{0} of {1} servers send no logs any more. Perhaps it is the network or the firewall of this server.", n, watched)
		if !a.shown {
			x.tell(a)
		}
		return // the alerts about single ones are a part of it now
	}
	single := func(k Key, last int64) {
		key := Silent + "|" + k.Host + "|" + k.App
		text := silentText(x.now.UnixMilli() - last)
		if a := x.open[key]; a != nil {
			x.seen[key], a.Text = true, text
		} else if x.now.Sub(since[k]) >= together {
			x.tell(x.begin(key, Alert{Kind: Silent, Host: k.Host, App: k.App, Start: last, Text: text}))
		}
	}
	for _, h := range gone {
		single(Key{h.Host, ""}, h.Last)
	}
	if !x.set.Silent.Apps {
		return
	}
	for _, k := range apps {
		s, own := Key{k.Host, k.App}, x.Watch(k.Host)
		if k.App == "" || own == "off" || slices.Contains(x.set.Silent.Skip, s) || slices.Contains(x.set.Silent.Skip, Key{k.Host, ""}) || slices.ContainsFunc(gone, func(h live.Known) bool { return h.Host == k.Host }) {
			continue
		}
		limit := x.patience(s, steadily)
		if n, err := strconv.Atoi(own); err == nil && limit > 0 {
			limit = max(limit, time.Duration(n)*time.Minute)
		}
		if over(s, k.Last, limit) {
			single(s, k.Last)
		}
	}
}

// back tells whether logs have come since a source went silent. If not, its alert ends only because the source is forgotten.
func (x *look) back(a *Alert) bool {
	return a.Host == "" || slices.ContainsFunc(x.Sources(), func(k live.Known) bool {
		return k.Host == a.Host && (a.App == "" || k.App == a.App) && k.Last > a.Start
	})
}

// skipped tells whether somebody has said that a silent source is all right.
func (x *look) skipped(a *Alert) bool {
	if a.Host == "" {
		return false
	}
	return x.Watch(a.Host) == "off" || slices.Contains(x.set.Silent.Skip, Key{a.Host, a.App}) || slices.Contains(x.set.Silent.Skip, Key{a.Host, ""})
}

func silentText(ms int64) say.Text {
	n := ms / 60000
	if n < 120 {
		return say.T("No logs for {0} minutes", n)
	}
	return say.T("No logs for {0} hours", n/60)
}

// patience says how long a source may be silent: three times as long as it usually is, and at least the time in the settings.
// 0 means that it is not watched, because it is new or often silent.
func (x *look) patience(k Key, most int) time.Duration {
	g := x.history.Gaps[k]
	if !x.history.knows(k, x.now) || g.Usual > most {
		return 0
	}
	return time.Duration(max(x.set.Silent.Minutes, 3*g.Usual)) * time.Minute
}

/* ---------- disks and logd itself ---------- */

func (x *look) disk(list []Disk) {
	for _, d := range list {
		if d.Total == 0 {
			continue
		}
		key, free := Disks+"|"+d.Name, float64(d.Free)*100/float64(d.Total)
		a := x.open[key]
		if a == nil && free < float64(x.set.Disk.Free) {
			a = x.begin(key, Alert{Kind: Disks, About: d.Name, Text: diskText(d, free)})
			x.tell(a)
		} else if a != nil && free < float64(x.set.Disk.Free)+2 {
			x.seen[key], a.Text = true, diskText(d, free)
		}
	}
}

func diskText(d Disk, free float64) say.Text {
	return say.T("Only {0}% is free: {1} GB of {2} GB", int(free), d.Free/1e9, d.Total/1e9)
}

func (x *look) system(h Health) {
	if h.Database {
		x.downAt = time.Time{}
	} else if x.downAt.IsZero() {
		x.downAt = x.now
	}
	lost := h.Lost - x.lost
	if x.lost = h.Lost; lost > 0 {
		x.lostAt = x.now
	}
	if !x.set.System.On {
		return
	}
	part := func(about string, on bool, text say.Text) *Alert {
		key := System + "|" + about
		a := x.open[key]
		if on && a == nil {
			a = &Alert{Kind: System, About: about, Text: text}
			if about == "database" { // it was off for a while before that became an alert
				a.Start = x.downAt.UnixMilli()
			}
			a = x.begin(key, *a)
			if about != "lost" {
				x.tell(a)
			}
		} else if on {
			x.seen[key], a.Text = true, text
		}
		return a
	}
	part("database", !x.downAt.IsZero() && x.now.Sub(x.downAt) >= downTime, say.T("The database is off. New logs wait on disk and are stored later."))
	limit := 50
	if x.open[System+"|queue"] != nil {
		limit = 40
	}
	part("queue", h.Queue >= limit, say.T("The queue on disk is {0}% full. When it is full, new logs are lost or have to wait on the servers.", h.Queue))
	if a := part("lost", !x.lostAt.IsZero() && x.now.Sub(x.lostAt) < lostTime, say.Text{}); a != nil {
		a.N += lost
		a.Text = say.T("Logs were lost, because they came over UDP faster than they could be stored: {0}", a.N)
		if !a.shown {
			x.tell(a)
		}
	}
}

/* ---------- new errors ---------- */

func (x *look) fresh() {
	list := x.Fresh()
	for key, a := range x.open {
		if a.Kind == New && x.set.New.On && x.now.UnixMilli()-a.Start < newTime.Milliseconds() {
			x.seen[key] = true
		}
	}
	if !x.set.New.On || x.now.Sub(x.Since()) < learned || x.now.Sub(x.started) < time.Minute {
		return
	}
	var where map[fault.ID][]string
	for i, g := range list {
		if i == maxNew {
			break
		}
		if where == nil {
			where = map[fault.ID][]string{}
			for _, b := range x.Recent(x.now) {
				for id := range b.By {
					where[id] = append(where[id], b.Host)
				}
			}
		}
		hosts := where[g.ID]
		if len(hosts) == 0 || x.open[New+"|"+g.ID.String()] != nil { // an old log that came late, or one with an exception
			continue
		}
		a := Alert{Kind: New, App: g.App, Fault: g.ID, Title: g.Line(), Text: say.T("A new error, it never came before")}
		if a.Host = hosts[0]; len(hosts) > 1 {
			slices.Sort(hosts)
			a.Host, a.Hosts = "", hosts
		}
		x.tell(x.begin(New+"|"+g.ID.String(), a))
	}
}

/* ---------- own rules ---------- */

func (x *look) texts() {
	for _, r := range x.own.set(x.set.Texts, x.Groups) {
		r.follow(x.Get)
		n, last := r.count(x.now)
		key := fmt.Sprintf("%s|%d", Texts, r.No)
		a := x.open[key]
		if a == nil && (n < r.Count || r.Off) {
			continue
		}
		if a == nil {
			a = x.begin(key, Alert{Kind: Texts, Rule: r.No, Name: r.Name, Query: r.Query, Peak: n, Text: r.text(n)})
			if last != nil {
				a.Host, a.App, a.Title, a.Fault = last.Host, last.App, brief(last.Msg), fault.ID(last.Fault)
			}
			x.tell(a)
			continue
		}
		if r.Off || n == 0 {
			continue // is over
		}
		x.seen[key] = true
		if n > a.Peak {
			a.Peak, a.Text = n, r.text(n)
		}
	}
}

/* ---------- lists and the file ---------- */

// List returns what is going on, the newest first, and what is over.
func (e *Engine) List() (open, past []Alert) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, a := range e.open {
		open = append(open, *a)
	}
	slices.SortFunc(open, func(a, b Alert) int { return cmp.Or(cmp.Compare(b.Start, a.Start), cmp.Compare(b.No, a.No)) })
	for i := len(e.past) - 1; i >= 0; i-- {
		past = append(past, *e.past[i])
	}
	return open, past
}

// Patience tells for every server after how many minutes without logs there is an alert. 0: it is not watched,
// -1: not known yet, because the server is new or logd has just started.
func (e *Engine) Patience() map[string]int {
	set := e.Settings()
	hosts := map[string]bool{}
	for _, k := range e.Sources() {
		hosts[k.Host] = true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]int{}
	if !set.Silent.On {
		return out
	}
	x := &look{Engine: e, now: time.Now(), set: set}
	for h := range hosts {
		if e.history == nil || !e.history.knows(Key{h, ""}, x.now) {
			out[h] = -1
		} else {
			out[h] = int(x.patience(Key{h, ""}, regularly).Minutes())
		}
	}
	return out
}

// Open is the number of alerts that are going on.
func (e *Engine) Open() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.open)
}

type file struct {
	At   int64    `json:"at"` // unix seconds
	Off  []span   `json:"off"`
	Next int64    `json:"next"`
	Open []*Alert `json:"open"`
	Past []*Alert `json:"past"`
	Keys []string `json:"keys"` // of Open
}

// Dump returns the alerts for the next start. It must be called now and then, because the time of the last call tells how long logd was off.
func (e *Engine) Dump(now time.Time) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f := file{At: now.Unix(), Off: e.off, Next: e.next, Past: e.past, Open: []*Alert{}}
	for k, a := range e.open {
		f.Open, f.Keys = append(f.Open, a), append(f.Keys, k)
	}
	return json.Marshal(f)
}

// Load reads what Dump has written. The counters begin again, so alerts about errors continue with what comes from now on.
func (e *Engine) Load(b []byte) error {
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.next, e.past, e.off = f.Next, f.Past, f.Off
	if now := e.started.Unix(); now-f.At > 60 {
		e.off = append(e.off, span{f.At, now})
	}
	e.off = slices.DeleteFunc(e.off, func(o span) bool { return o.To < e.started.Unix()-int64(2*week/time.Second) })
	for i, a := range f.Open {
		if i < len(f.Keys) {
			a.key, a.shown, a.total = f.Keys[i], true, -a.N
			e.open[a.key] = a
		}
	}
	return nil
}

func brief(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if r := []rune(s); len(r) > 300 {
		return string(r[:300]) + "…"
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
