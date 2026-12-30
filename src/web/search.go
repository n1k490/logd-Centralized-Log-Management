package web

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"logd/internal/filter"
	"logd/internal/live"
	"logd/internal/say"
	"logd/internal/state"
	"logd/internal/store"
)

const (
	pageRows  = 500 // records of one page
	searches  = 3   // so many run at the same time, the others wait
	pageLimit = 10 * time.Minute
	latest    = 4102444800000 // the year 2100, the database cannot count much further
)

// span reads the time of a search: last=86400000 (ms until now), from=...&to=... (unix ms), or nothing for everything that is stored.
func (s *Server) span(ctx context.Context, q url.Values) (from, to int64, err error) {
	num := func(name string) int64 { n, _ := strconv.ParseInt(q.Get(name), 10, 64); return n }
	if from, to = num("from"), num("to"); from > 0 && to > 0 {
		if to = min(to, latest); from >= to {
			return 0, 0, fail(say.T("The end must be later than the start"))
		}
		return from, to, nil
	}
	db := s.Writer.DB
	now := time.Now().UnixMilli()
	if to, err = db.Newest(ctx, now); err != nil { // the clock of a server may be a little ahead
		return 0, 0, err
	}
	to = max(now, to+1)
	if last := num("last"); last > 0 {
		return now - last, to, nil
	}
	hot, archive, err := db.Spans(ctx)
	if err != nil {
		return 0, 0, err
	}
	from = now - time.Hour.Milliseconds()
	for _, x := range []store.Span{hot, archive} {
		if x.To > 0 {
			from = min(from, x.From)
		}
	}
	return from, to, nil
}

// search looks through the stored logs and sends what it finds step by step, one JSON object per line.
func (s *Server) search(w http.ResponseWriter, r *http.Request, u *session) error {
	q := r.URL.Query()
	f, err := s.filter(q)
	if err != nil {
		return fail(say.From(err))
	}
	if err := s.database(); err != nil {
		return err
	}
	ctx := r.Context()
	from, to, err := s.span(ctx, q)
	if err != nil {
		return err
	}
	hot, archive, err := s.Writer.DB.Spans(ctx)
	if err != nil {
		return err
	}
	bars, _ := strconv.Atoi(q.Get("bars"))
	have, _ := strconv.Atoi(q.Get("have")) // a search that goes on after a break: records that the page already has, and the time it has reached
	at, _ := strconv.ParseInt(q.Get("at"), 10, 64)
	look := &store.Search{DB: s.Writer.DB, F: &f, From: from, To: to, Old: q.Get("old") == "1", Rows: max(0, pageRows-have), At: at, Axis: store.NewAxis(from, to, min(max(bars, 20), 400), s.Loc)}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	out := make([]byte, 0, 64<<10)
	push := func() error {
		rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if _, err := w.Write(append(out, '\n')); err != nil {
			return err
		}
		out = out[:0]
		return rc.Flush()
	}
	number := func(name string, n int64) {
		out = strconv.AppendInt(append(append(append(out, `,"`...), name...), `":`...), n, 10)
	}

	first := hot.From
	if archive.To > 0 && (first == 0 || archive.From < first) {
		first = archive.From
	}
	out = append(out, `{"k":"plan"`...)
	number("from", from)
	number("to", to)
	number("first", first) // the oldest stored log
	number("fast", hot.From)
	out = strconv.AppendFloat(append(out, `,"indexed":`...), s.Keeper.Indexed(), 'f', 3, 64)
	edges, _ := json.Marshal(look.Axis.Edges)
	out = append(append(append(out, `,"edges":`...), edges...), '}')
	if push() != nil {
		return nil
	}

	select {
	case s.searching <- struct{}{}:
	default:
		if out = append(out, `{"k":"wait"}`...); push() != nil {
			return nil
		}
		select {
		case s.searching <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
	}
	defer func() { <-s.searching }()

	began := time.Now()
	err = look.Run(ctx, func(st *store.Step) error {
		out = append(out, `{"k":"step"`...)
		number("from", st.From)
		number("to", st.To)
		out = append(strconv.AppendFloat(append(out, `,"done":`...), st.Done, 'f', 4, 64), `,"bars":[`...)
		for i, b := range sorted(st.Bars, func(a, b [2]int) int { return slices.Compare(a[:], b[:]) }) {
			if i > 0 {
				out = append(out, ',')
			}
			out = strconv.AppendInt(append(out, '['), int64(b[0]), 10)
			out = strconv.AppendInt(append(out, ','), int64(b[1]), 10)
			out = append(strconv.AppendInt(append(out, ','), st.Bars[b], 10), ']')
		}
		out = append(out, `],"src":[`...)
		for i, k := range sorted(st.Sources, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) }) {
			if i > 0 {
				out = append(out, ',')
			}
			out = live.AppendString(append(out, '['), k[0])
			out = live.AppendString(append(out, ','), k[1])
			out = append(strconv.AppendInt(append(out, ','), st.Sources[k], 10), ']')
		}
		out = append(append(append(out, `],"rows":`...), list(st.Rows)...), '}')
		return push()
	})
	if ctx.Err() != nil {
		return nil // nobody is there any more
	}
	if err != nil {
		log.Printf("web: search: %v", err)
		text := say.From(err)
		if store.Lost(err) {
			text = databaseOff.text
		}
		b, _ := json.Marshal(text)
		out = append(append(append(out[:0], `{"k":"bad","say":`...), b...), '}')
		push()
		return nil
	}
	out = append(out[:0], `{"k":"end"`...)
	number("ms", time.Since(began).Milliseconds())
	out = append(out, '}')
	push()
	return nil
}

func sorted[K comparable, V any](m map[K]V, compare func(a, b K) int) []K {
	l := make([]K, 0, len(m))
	for k := range m {
		l = append(l, k)
	}
	slices.SortFunc(l, compare)
	return l
}

// rows returns the next page of a search: the records that come after a given one.
func (s *Server) rows(w http.ResponseWriter, r *http.Request, u *session) error {
	q := r.URL.Query()
	f, err := s.filter(q)
	if err != nil {
		return fail(say.From(err))
	}
	var n [5]int64
	for i, name := range []string{"from", "to", "ts", "id", "edge"} {
		if n[i], err = strconv.ParseInt(q.Get(name), 10, 64); err != nil {
			return fail(say.T("{0} must be a number", name))
		}
	}
	if err := s.database(); err != nil {
		return err
	}
	look := &store.Search{DB: s.Writer.DB, F: &f, From: n[0], To: n[1], Old: q.Get("old") == "1"}
	ctx, cancel := context.WithTimeout(r.Context(), pageLimit)
	defer cancel()
	l, err := look.After(ctx, n[2], n[3], n[4], pageRows)
	if err != nil {
		return err
	}
	return sendJSON(w, list(l))
}

// near returns the lines around a record as they stand in the log: of the same application or of the whole server.
func (s *Server) near(w http.ResponseWriter, r *http.Request, u *session) error {
	q := r.URL.Query()
	id, err := strconv.ParseUint(q.Get("id"), 10, 64)
	if err != nil || id == 0 {
		return fail(say.T("{0} must be a number", "id"))
	}
	ts, err := strconv.ParseInt(q.Get("ts"), 10, 64)
	if err != nil {
		return fail(say.T("{0} must be a number", "ts"))
	}
	if err := s.database(); err != nil {
		return err
	}
	f := filter.Filter{Host: q.Get("host")}
	if q.Has("app") {
		f = filter.Filter{Sources: map[[2]string]bool{{f.Host, q.Get("app")}: true}}
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	db := s.Writer.DB
	var before, after [][]byte
	if side := q.Get("side"); side != "after" {
		if before, err = db.Near(ctx, &f, id, ts, false, pageRows/2); err != nil {
			return err
		}
		slices.Reverse(before)
		id-- // the record itself comes first after them
		if side == "before" {
			return sendJSON(w, list(before))
		}
	}
	if after, err = db.Near(ctx, &f, id, ts, true, pageRows/2); err != nil {
		return err
	}
	return sendJSON(w, list(append(before, after...)))
}

const exports = 2 // so many run at the same time

// export sends everything that a search finds as one file.
func (s *Server) export(w http.ResponseWriter, r *http.Request, u *session) error {
	q := r.URL.Query()
	f, err := s.filter(q)
	if err != nil {
		return fail(say.From(err))
	}
	if err := s.database(); err != nil {
		return err
	}
	format := q.Get("format")
	if format != "log" && format != "csv" && format != "json" {
		return fail(say.T("The format must be log, csv or json"))
	}
	from, to, err := s.span(r.Context(), q)
	if err != nil {
		return err
	}
	select {
	case s.exporting <- struct{}{}:
		defer func() { <-s.exporting }()
	default:
		return failure{http.StatusServiceUnavailable, say.T("{0} exports are running already. Try again when one of them is finished.", exports)}
	}
	x := &store.Export{DB: s.Writer.DB, F: &f, From: from, To: to, Format: format, Prefix: q.Get("names") == "1", Names: s.hostNames(), Loc: s.Loc}

	stamp := func(ms int64) string { return time.UnixMilli(ms).In(s.Loc).Format("20060102-1504") }
	name := "logd_" + stamp(from) + "_" + stamp(to) + "." + map[string]string{"log": "log", "csv": "csv", "json": "jsonl"}[format]
	kind := map[string]string{"log": "text/plain; charset=utf-8", "csv": "text/csv; charset=utf-8", "json": "application/x-ndjson"}[format]
	var out io.Writer = &patient{w, http.NewResponseController(w), 0}
	sent := out.(*patient)
	var gz *gzip.Writer
	if q.Get("gz") == "1" {
		name, kind = name+".gz", "application/gzip"
		gz, _ = gzip.NewWriterLevel(out, gzip.BestSpeed)
		out = gz
	}
	h := w.Header()
	h.Set("Content-Type", kind)
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	b, _ := json.Marshal(q)
	began := time.Now()
	s.audit(r, u, "export of %s: %s", name, b)
	sent.rc.Flush() // the download begins, even if the first record is found much later
	err = x.Run(r.Context(), out)
	if err == nil && gz != nil {
		err = gz.Close()
	}
	if err == nil {
		s.audit(r, u, "export of %s is complete: %d bytes in %v", name, sent.n, time.Since(began).Round(time.Millisecond))
		return nil
	}
	s.audit(r, u, "export of %s was cut off after %d bytes: %v", name, sent.n, err)
	panic(http.ErrAbortHandler) // the browser must not take the first part for the whole file
}

// patient gives every write its own time, so that a large file may take long, but a browser that has stopped reading is noticed.
type patient struct {
	w  io.Writer
	rc *http.ResponseController
	n  int64
}

func (p *patient) Write(b []byte) (int, error) {
	p.rc.SetWriteDeadline(time.Now().Add(2 * time.Minute))
	n, err := p.w.Write(b)
	p.n += int64(n)
	return n, err
}

// HostName returns the name that the pages show for a server.
func HostName(hub *live.Hub, st *state.Store, ip string) string {
	if h := st.Get().Hosts[ip]; h.Name != "" {
		return h.Name
	}
	name, last := ip, int64(0)
	for _, k := range hub.Known() {
		if k.Host == ip && k.Hostname != "" && k.Last > last {
			name, last = k.Hostname, k.Last
		}
	}
	return name
}

// hostNames returns the names that the pages show instead of the IP addresses.
func (s *Server) hostNames() map[string]string {
	out := map[string]string{}
	for _, k := range s.Hub.Known() {
		if k.Hostname != "" && k.Hostname != k.Host {
			out[k.Host] = k.Hostname
		}
	}
	for ip, x := range s.State.Get().Hosts {
		if x.Name != "" {
			out[ip] = x.Name
		}
	}
	return out
}

/* ---------- saved searches ---------- */

func (s *Server) saved(w http.ResponseWriter, r *http.Request, u *session) error {
	l := s.State.Get().Saved[u.User]
	if l == nil {
		l = []state.Saved{}
	}
	return send(w, l)
}

func (s *Server) save(w http.ResponseWriter, r *http.Request, u *session) error {
	var x state.Saved
	if err := read(r, &x); err != nil {
		return err
	}
	if err := s.State.Update(func(d *state.Data) error { return d.SaveSearch(u.User, x) }); err != nil {
		return fail(say.From(err))
	}
	return send(w, map[string]bool{"ok": true})
}

func (s *Server) unsave(w http.ResponseWriter, r *http.Request, u *session) error {
	var x struct{ Name string }
	if err := read(r, &x); err != nil {
		return err
	}
	if err := s.State.Update(func(d *state.Data) error { d.DeleteSearch(u.User, x.Name); return nil }); err != nil {
		return err
	}
	return send(w, map[string]bool{"ok": true})
}
