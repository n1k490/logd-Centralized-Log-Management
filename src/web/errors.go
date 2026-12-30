package web

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"logd/internal/event"
	"logd/internal/fault"
	"logd/internal/filter"
	"logd/internal/notify"
	"logd/internal/say"
	"logd/internal/state"
	"logd/internal/store"
	"logd/internal/watch"
)

const (
	mostErrors = 300 // kinds of errors in one list
	errorBars  = 60
)

// filter reads the filter of a page. An error also stands for those that it has taken over.
func (s *Server) filter(q url.Values) (filter.Filter, error) {
	f, err := filter.Read(q)
	f.Grouped = s.State.Grouped
	for id := range f.Faults {
		f.Faults = s.family(fault.ID(id))
	}
	return f, err
}

func (s *Server) family(id fault.ID) map[uint64]bool {
	out := map[uint64]bool{}
	for _, x := range s.Faults.Family(id) {
		out[uint64(x)] = true
	}
	return out
}

// errorRow is one kind of error in a list.
type errorRow struct {
	ID     fault.ID    `json:"id"`
	App    string      `json:"app"`
	Logger string      `json:"logger"`
	Level  event.Level `json:"level"`
	Title  string      `json:"title"` // "…" stands where it is different every time
	Class  string      `json:"class"`
	Cause  string      `json:"cause"`
	Place  string      `json:"place"`
	Rest   bool        `json:"rest"`
	Known  int64       `json:"known"` // unix ms, it came for the first time

	N       int64       `json:"n"` // in the time that was asked for, and the same for the rest
	First   int64       `json:"first"`
	Last    int64       `json:"last"`
	Sources []sourceRow `json:"sources"`
	Bars    [][2]int64  `json:"bars"`
	Quiet   bool        `json:"quiet"` // there is an exception for all of it
}

type sourceRow struct {
	Host  string `json:"host"`
	App   string `json:"app"`
	N     int64  `json:"n"`
	First int64  `json:"first"`
	Last  int64  `json:"last"`
	Quiet bool   `json:"quiet"`
}

func (r *errorRow) tell(g *fault.Group) bool {
	if g == nil {
		return false
	}
	r.App, r.Logger, r.Level, r.Title, r.Class, r.Cause, r.Place, r.Rest, r.Known = g.App, g.Logger, g.Level, g.Title(), g.Class, g.CauseText(), g.Place, g.Rest, g.First
	return true
}

// describe fills in what is known about an error. If nothing is known any more, a stored record tells it.
func (s *Server) describe(ctx context.Context, r *errorRow) {
	if r.tell(s.Faults.Get(r.ID)) {
		return
	}
	rows, err := s.Writer.DB.LastOf(ctx, &filter.Filter{Faults: map[uint64]bool{uint64(r.ID): true}}, time.Now().UnixMilli()+int64(time.Hour/time.Millisecond), 1)
	if err != nil || len(rows) == 0 {
		return
	}
	var e [11]any
	if json.Unmarshal(rows[0], &e) != nil {
		return
	}
	msg, _ := e[8].(string)
	app, _ := e[3].(string)
	logger, _ := e[6].(string)
	body, _ := e[7].(float64)
	r.tell(fault.Describe(&event.Event{App: app, Logger: logger, Msg: msg, Body: uint16(body), Level: event.Error}))
}

// errors lists the kinds of errors of a time.
func (s *Server) errors(w http.ResponseWriter, r *http.Request, u *session) error {
	q := r.URL.Query()
	f, err := s.filter(url.Values{"src": q["src"]})
	if err != nil {
		return fail(say.From(err))
	}
	text := filter.Filter{Text: q.Get("t")}
	if err := text.Prepare(); err != nil || len(text.Text) > 2000 {
		return fail(say.T("The text is too long"))
	}
	if err := s.database(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	from, to, err := s.span(ctx, q)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	rows, err := s.Writer.DB.Faults(ctx, &f, from, to, nil)
	if err != nil {
		return err
	}
	moved := s.Faults.Moved()
	all := map[fault.ID]*errorRow{}
	for _, x := range rows {
		id := fault.ID(x.Fault)
		if n, ok := moved[id]; ok {
			id = n
		}
		g := all[id]
		if g == nil {
			g = &errorRow{ID: id, App: x.App, First: x.First, Last: x.Last, Quiet: true}
			all[id] = g
		}
		i := slices.IndexFunc(g.Sources, func(y sourceRow) bool { return y.Host == x.Host && y.App == x.App })
		if i < 0 {
			i = len(g.Sources)
			g.Sources = append(g.Sources, sourceRow{Host: x.Host, App: x.App, First: x.First, Last: x.Last, Quiet: s.Faults.Quiet(id, x.Host, x.App, now)})
		}
		p := &g.Sources[i]
		p.N, p.First, p.Last = p.N+x.N, min(p.First, x.First), max(p.Last, x.Last)
		g.Quiet = g.Quiet && p.Quiet
	}
	withQuiet := q.Get("quiet") == "1"
	list, quiet, quietN, total := []*errorRow{}, 0, int64(0), int64(0)
	for _, g := range all {
		if g.Quiet {
			quiet++
		}
		kept := g.Sources[:0]
		for _, x := range g.Sources {
			if x.Quiet && !withQuiet {
				quietN += x.N
				continue
			}
			kept = append(kept, x)
			g.N += x.N
			g.First, g.Last = min(g.First, x.First), max(g.Last, x.Last)
		}
		if g.Sources = kept; len(kept) == 0 {
			continue
		}
		if g.First, g.Last = kept[0].First, kept[0].Last; len(kept) > 1 {
			for _, x := range kept {
				g.First, g.Last = min(g.First, x.First), max(g.Last, x.Last)
			}
		}
		if g.tell(s.Faults.Get(g.ID)); q.Get("t") != "" && !text.Fits(g.App+" "+g.Logger+" "+g.Title+" "+g.Class+" "+g.Cause+" "+g.Place) {
			continue
		}
		if q.Get("new") == "1" && g.Known < from {
			continue
		}
		slices.SortFunc(kept, func(a, b sourceRow) int { return cmp.Or(cmp.Compare(b.N, a.N), cmp.Compare(a.Host, b.Host)) })
		list = append(list, g)
		total += g.N
	}
	slices.SortFunc(list, func(a, b *errorRow) int {
		c := 0
		switch q.Get("sort") {
		case "last":
			c = cmp.Compare(b.Last, a.Last)
		case "new":
			c = cmp.Compare(b.Known, a.Known)
		}
		return cmp.Or(c, cmp.Compare(b.N, a.N), cmp.Compare(b.Last, a.Last), cmp.Compare(a.ID, b.ID))
	})
	kinds := len(list)
	list = list[:min(mostErrors, len(list))]
	for until := time.Now().Add(5 * time.Second); ctx.Err() == nil; { // only if the file with the errors was lost
		i := slices.IndexFunc(list, func(g *errorRow) bool { return g.Title == "" && g.Class == "" && g.Level == 0 })
		if i < 0 || time.Now().After(until) {
			break
		}
		if s.describe(ctx, list[i]); list[i].Level == 0 {
			list[i].Level = event.Error // so that nobody looks for it again
		}
	}

	axis := store.NewAxis(from, to, errorBars, s.Loc)
	if len(list) > 0 {
		f.Faults = map[uint64]bool{}
		for _, g := range list {
			for id := range s.family(g.ID) {
				f.Faults[id] = true
			}
		}
		var skip []store.Quiet
		if !withQuiet {
			skip = watch.QuietIn(s.State.Get().Exceptions, s.Faults.Groups, now)
		}
		bars, err := s.Writer.DB.FaultBars(ctx, &f, axis, from, to, skip)
		if err != nil {
			return err
		}
		sums := map[fault.ID]map[int]int64{}
		for id, b := range bars {
			g := fault.ID(id)
			if n, ok := moved[g]; ok {
				g = n
			}
			if sums[g] == nil {
				sums[g] = b
				continue
			}
			for i, n := range b {
				sums[g][i] += n
			}
		}
		for _, g := range list {
			g.Bars = pairs(sums[g.ID])
		}
	}
	return send(w, map[string]any{"from": from, "to": to, "edges": axis.Edges, "errors": list, "kinds": kinds, "total": total, "quiet": quiet, "quiet_n": quietN, "since": s.Faults.Since.UnixMilli()})
}

func pairs(m map[int]int64) [][2]int64 {
	out := make([][2]int64, 0, len(m))
	for i, n := range m {
		out = append(out, [2]int64{int64(i), n})
	}
	slices.SortFunc(out, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
	return out
}

// oneError tells everything about one kind of error. With brief=1 only what does not need the database.
func (s *Server) oneError(w http.ResponseWriter, r *http.Request, u *session) error {
	q := r.URL.Query()
	id, err := strconv.ParseUint(q.Get("id"), 16, 64)
	if err != nil || id == 0 {
		return fail(say.T("{0} must be a number", "id"))
	}
	g := &errorRow{ID: fault.ID(id), Sources: []sourceRow{}}
	if x := s.Faults.Get(g.ID); x != nil {
		g.ID = x.ID
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if q.Get("brief") == "1" {
		s.describe(ctx, g)
		return send(w, g)
	}
	if err := s.database(); err != nil {
		return err
	}
	s.describe(ctx, g)
	f := filter.Filter{Faults: s.family(g.ID)}
	from, to, err := s.span(ctx, q)
	if err != nil {
		return err
	}
	rows, err := s.Writer.DB.Faults(ctx, &f, from, to, nil)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	for _, x := range rows {
		i := slices.IndexFunc(g.Sources, func(y sourceRow) bool { return y.Host == x.Host && y.App == x.App })
		if i < 0 {
			i = len(g.Sources)
			g.Sources = append(g.Sources, sourceRow{Host: x.Host, App: x.App, First: x.First, Last: x.Last, Quiet: s.Faults.Quiet(g.ID, x.Host, x.App, now)})
		}
		p := &g.Sources[i]
		p.N, p.First, p.Last = p.N+x.N, min(p.First, x.First), max(p.Last, x.Last)
		g.N += x.N
	}
	if len(g.Sources) > 0 {
		g.First, g.Last = g.Sources[0].First, g.Sources[0].Last
		for _, x := range g.Sources {
			g.First, g.Last = min(g.First, x.First), max(g.Last, x.Last)
		}
	}
	slices.SortFunc(g.Sources, func(a, b sourceRow) int { return cmp.Or(cmp.Compare(b.N, a.N), cmp.Compare(a.Host, b.Host)) })
	axis := store.NewAxis(from, to, errorBars, s.Loc)
	bars, err := s.Writer.DB.FaultBars(ctx, &f, axis, from, to, nil)
	if err != nil {
		return err
	}
	sum := map[int]int64{}
	for _, b := range bars {
		for i, n := range b {
			sum[i] += n
		}
	}
	g.Bars = pairs(sum)
	last, err := s.Writer.DB.LastOf(ctx, &f, to, 1)
	if err != nil {
		return err
	}
	exceptions := []fault.Exception{}
	for _, x := range s.State.Get().Exceptions {
		if x.Kind != 0 && f.Faults[uint64(x.Kind)] && !x.Over(now) {
			exceptions = append(exceptions, x)
		}
	}
	return send(w, map[string]any{"error": g, "from": from, "to": to, "edges": axis.Edges, "last": json.RawMessage(list(last)), "exceptions": exceptions})
}

/* ---------- exceptions ---------- */

type exceptionRow struct {
	fault.Exception
	Hits fault.Hits `json:"hits"`
}

func (s *Server) exceptions(w http.ResponseWriter, r *http.Request, u *session) error {
	hits, now := s.Faults.Hits(), time.Now().UnixMilli()
	out := []exceptionRow{}
	for _, x := range s.State.Get().Exceptions {
		if x.Over(now) {
			continue
		}
		if g := s.Faults.Get(x.Kind); g != nil {
			x.Title = g.Line()
		}
		out = append(out, exceptionRow{x, hits[x.No]})
	}
	return send(w, out)
}

func (s *Server) addException(w http.ResponseWriter, r *http.Request, u *session) error {
	var q struct {
		Kind            fault.ID
		Text, Host, App string
		Regex           bool
		Hours           int // 0: for good
		Note            string
	}
	if err := read(r, &q); err != nil {
		return err
	}
	now := time.Now()
	x := fault.Exception{Kind: q.Kind, Text: q.Text, Regex: q.Regex, Host: q.Host, App: q.App, Note: q.Note, By: u.User, At: now.UnixMilli()}
	if q.Hours < 0 || q.Hours > 24*3650 {
		return fail(say.T("The time is not valid"))
	} else if q.Hours > 0 {
		x.Until = now.Add(time.Duration(q.Hours) * time.Hour).UnixMilli()
	}
	if q.Kind != 0 {
		g := s.Faults.Get(q.Kind)
		if g == nil {
			return fail(say.T("This error is not known any more"))
		}
		x.Kind, x.Title = g.ID, g.Line()
	}
	err := s.State.Update(func(d *state.Data) (err error) { x, err = d.AddException(x); return err })
	if err != nil {
		return fail(say.From(err))
	}
	s.audit(r, u, "exception %d: error=%s text=%q server=%q application=%q hours=%d (%s)", x.No, x.Kind, x.Text, x.Host, x.App, q.Hours, x.Title)
	return send(w, map[string]int{"no": x.No})
}

func (s *Server) deleteException(w http.ResponseWriter, r *http.Request, u *session) error {
	var q struct{ No int }
	if err := read(r, &q); err != nil {
		return err
	}
	if err := s.State.Update(func(d *state.Data) error { d.DeleteException(q.No); return nil }); err != nil {
		return err
	}
	s.audit(r, u, "exception %d deleted", q.No)
	return send(w, map[string]bool{"ok": true})
}

/* ---------- alerts ---------- */

type alertRow struct {
	watch.Alert
	Who  say.Text `json:"who"`
	High bool     `json:"high"`
	Skip bool     `json:"skip"` // nobody watches this source any more
}

func (s *Server) alerts(w http.ResponseWriter, r *http.Request, u *session) error {
	names := s.hostNames()
	name := func(ip string) string { return cmp.Or(names[ip], ip) }
	d := s.State.Get()
	rows := func(l []watch.Alert) []alertRow {
		out := make([]alertRow, len(l))
		for i, a := range l {
			skip := a.Kind == watch.Silent && a.Host != "" && (d.Hosts[a.Host].Silent == "off" || slices.Contains(d.Watch.Silent.Skip, watch.Key{Host: a.Host, App: a.App}))
			out[i] = alertRow{a, a.Who(name), a.High(), skip}
		}
		return out
	}
	open, past := s.Alerts.List()
	return send(w, map[string]any{"open": rows(open), "past": rows(past), "sent": d.Notify.Any()})
}

func (s *Server) watched(w http.ResponseWriter, r *http.Request, u *session) error {
	d := s.State.Get()
	return send(w, map[string]any{"settings": d.Watch, "sent": d.Notify.Any()})
}

func (s *Server) setWatched(w http.ResponseWriter, r *http.Request, u *session) error {
	var q watch.Settings
	if err := read(r, &q); err != nil {
		return err
	}
	if err := s.State.Update(func(d *state.Data) error { return d.SetWatch(q) }); err != nil {
		return fail(say.From(err))
	}
	s.Alerts.Rules()
	now := s.State.Get().Watch
	b, _ := json.Marshal(now)
	s.audit(r, u, "alerts changed: %s", b)
	return send(w, now)
}

// skip switches the alert about a silent server or application on or off.
func (s *Server) skip(w http.ResponseWriter, r *http.Request, u *session) error {
	var q struct {
		Host, App string
		On        bool // watch it again
	}
	if err := read(r, &q); err != nil {
		return err
	}
	if q.Host == "" || len(q.Host) > 100 || len(q.App) > 200 {
		return fail(say.T("The name of the server or application is not valid"))
	}
	k := watch.Key{Host: q.Host, App: q.App}
	err := s.State.Update(func(d *state.Data) error {
		d.Watch.Silent.Skip = slices.DeleteFunc(d.Watch.Silent.Skip, func(x watch.Key) bool { return x == k })
		h := d.Hosts[q.Host]
		if q.App != "" && !q.On {
			d.Watch.Silent.Skip = append(d.Watch.Silent.Skip, k)
		} else if q.App == "" {
			h.Silent = map[bool]string{true: "", false: "off"}[q.On]
			if d.Hosts[q.Host] = h; h == (state.Host{}) {
				delete(d.Hosts, q.Host)
			}
		}
		return d.Watch.Check()
	})
	if err != nil {
		return fail(say.From(err))
	}
	s.audit(r, u, "silence of server=%q application=%q: watched=%v", q.Host, q.App, q.On)
	return send(w, map[string]bool{"ok": true})
}

/* ---------- channels ---------- */

func (s *Server) channels(w http.ResponseWriter, r *http.Request, u *session) error {
	set := s.State.Get().Notify.Clone()
	pass, token := set.Mail.Pass != "", set.Telegram.Token != ""
	set.Mail.Pass, set.Telegram.Token = "", "" // they never leave the server
	scripts, err := s.Notify.ListScripts()
	if err != nil {
		log.Printf("web: scripts: %v", err)
	}
	return send(w, map[string]any{"settings": set, "has_pass": pass, "has_token": token, "status": s.Notify.Status(), "scripts": scripts, "scripts_dir": s.Notify.Scripts, "places": notify.Places})
}

func (s *Server) setChannels(w http.ResponseWriter, r *http.Request, u *session) error {
	q := s.State.Get().Notify.Clone()
	q.Mail.Pass, q.Telegram.Token = "", ""
	if err := read(r, &q); err != nil {
		return err
	}
	if err := s.State.Update(func(d *state.Data) error {
		q.Keep(d.Notify)
		if err := q.Check(); err != nil {
			return err
		}
		d.Notify = q
		return nil
	}); err != nil {
		return fail(say.From(err))
	}
	s.Notify.Again()
	s.audit(r, u, "messages changed: mail=%v (%s to %v), telegram=%v (chats %v), zabbix=%v (%s, host %s), script=%v (%q %q), language=%s", q.Mail.On, q.Mail.Host, q.Mail.To, q.Telegram.On, q.Telegram.Chats, q.Zabbix.On, q.Zabbix.Server, q.Zabbix.Host, q.Script.On, q.Script.File, q.Script.Args, q.Lang)
	return s.channels(w, r, u)
}

// testChannel sends a message with settings that are not saved yet.
func (s *Server) testChannel(w http.ResponseWriter, r *http.Request, u *session) error {
	old := s.State.Get().Notify
	q := struct {
		Channel  string
		Settings any
	}{}
	set := old.Clone()
	set.Mail.Pass, set.Telegram.Token = "", ""
	q.Settings = &set
	if err := read(r, &q); err != nil {
		return err
	}
	set.Keep(old)
	set.Mail.On, set.Telegram.On, set.Zabbix.On, set.Script.On = q.Channel == notify.ByMail, q.Channel == notify.ByTelegram, q.Channel == notify.ByZabbix, q.Channel == notify.ByScript
	if !set.Any() {
		return fail(say.T("There is no such place for messages"))
	}
	if err := set.Check(); err != nil {
		return fail(say.From(err))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 70*time.Second)
	defer cancel()
	output, err := s.Notify.Test(ctx, q.Channel, set)
	s.audit(r, u, "test message by %s: %s", q.Channel, map[bool]string{true: "sent", false: fmt.Sprint(err)}[err == nil])
	if err != nil {
		return fail(say.From(err))
	}
	return send(w, map[string]any{"ok": true, "output": output})
}

func (s *Server) findChats(w http.ResponseWriter, r *http.Request, u *session) error {
	old := s.State.Get().Notify
	q := old.Clone()
	q.Telegram.Token = ""
	if err := read(r, &q.Telegram); err != nil {
		return err
	}
	q.Keep(old)
	if q.Telegram.Token == "" {
		return fail(say.T("Write the token of the bot first"))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	l, err := q.Telegram.Find(ctx)
	if err != nil {
		return fail(say.From(err))
	}
	return send(w, l)
}
