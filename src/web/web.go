// Package web is the web interface: static files, login, the live stream and the settings.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"logd/internal/ad"
	"logd/internal/fault"
	"logd/internal/intake"
	"logd/internal/live"
	"logd/internal/notify"
	"logd/internal/queue"
	"logd/internal/say"
	"logd/internal/state"
	"logd/internal/store"
	"logd/internal/watch"
)

//go:embed static
var static embed.FS

// Server has everything the pages need.
type Server struct {
	Hub     *live.Hub
	State   *state.Store
	Intake  *intake.Server
	Writer  *store.Writer
	Keeper  *store.Keeper
	Faults  *fault.Tracker
	Alerts  *watch.Engine
	Notify  *notify.Sender
	Domain  ad.Client // login with Active Directory
	Loc     *time.Location
	Version string
	Rate    func() int64 // lines received in the last second
	Started time.Time
	Secure  bool // cookies only over HTTPS

	sessions  *sessions
	limit     limiter
	hashing   chan struct{} // password checks are expensive, so only a few run at once
	asking    chan struct{} // the same for questions to the domain
	searching chan struct{} // the same for searches
	exporting chan struct{}
	etag      map[string]string
}

// Handler builds the routes. dir is where sessions are kept over a restart.
func (s *Server) Handler(dir string) (http.Handler, error) {
	s.hashing, s.asking, s.searching, s.exporting = make(chan struct{}, 2), make(chan struct{}, asks), make(chan struct{}, searches), make(chan struct{}, exports)
	s.sessions = openSessions(dir)
	files, err := fs.Sub(static, "static")
	if err != nil {
		return nil, err
	}
	s.etag = map[string]string{}
	if err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(files, p)
		h := sha256.Sum256(b)
		s.etag["/"+p] = `"` + hex.EncodeToString(h[:8]) + `"`
		return err
	}); err != nil {
		return nil, err
	}
	s.etag["/"] = s.etag["/index.html"]

	mux := http.NewServeMux()
	fileServer := http.FileServerFS(files)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		tag, ok := s.etag[path.Clean(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", tag)
		w.Header().Set("Cache-Control", "no-cache") // ask every time, the answer is usually "not changed"
		if strings.HasSuffix(r.URL.Path, ".woff2") {
			w.Header().Set("Content-Type", "font/woff2")
		}
		fileServer.ServeHTTP(w, r)
	})
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	for route, h := range s.routes() {
		mux.HandleFunc(route, s.guard(h.role, h.f))
	}
	return s.common(mux), nil
}

type route struct {
	role string // the lowest one that may do it
	f    func(http.ResponseWriter, *http.Request, *session) error
}

// routes is everything that somebody can do after the login.
func (s *Server) routes() map[string]route {
	return map[string]route{
		"GET /api/me":                 {state.Viewer, s.me},
		"GET /api/live":               {state.Viewer, s.live},
		"GET /api/older":              {state.Viewer, s.older},
		"GET /api/search":             {state.Viewer, s.search},
		"GET /api/rows":               {state.Viewer, s.rows},
		"GET /api/near":               {state.Viewer, s.near},
		"GET /api/export":             {state.Viewer, s.export},
		"GET /api/saved":              {state.Viewer, s.saved},
		"PUT /api/saved":              {state.Viewer, s.save},
		"DELETE /api/saved":           {state.Viewer, s.unsave},
		"GET /api/status":             {state.Viewer, s.status},
		"GET /api/hosts":              {state.Viewer, s.hosts},
		"PUT /api/hosts":              {state.Editor, s.setHost},
		"PUT /api/groups":             {state.Editor, s.setGroups},
		"POST /api/groups/move":       {state.Editor, s.move},
		"GET /api/retention":          {state.Viewer, s.retention},
		"POST /api/retention/preview": {state.Editor, s.previewRetention},
		"PUT /api/retention":          {state.Editor, s.setRetention},
		"GET /api/errors":             {state.Viewer, s.errors},
		"GET /api/error":              {state.Viewer, s.oneError},
		"GET /api/exceptions":         {state.Viewer, s.exceptions},
		"POST /api/exceptions":        {state.Editor, s.addException},
		"DELETE /api/exceptions":      {state.Editor, s.deleteException},
		"GET /api/alerts":             {state.Viewer, s.alerts},
		"GET /api/watch":              {state.Viewer, s.watched},
		"PUT /api/watch":              {state.Editor, s.setWatched},
		"POST /api/watch/skip":        {state.Editor, s.skip},
		"GET /api/notify":             {state.Admin, s.channels},
		"PUT /api/notify":             {state.Admin, s.setChannels},
		"POST /api/notify/test":       {state.Admin, s.testChannel},
		"POST /api/notify/chats":      {state.Admin, s.findChats},
		"GET /api/users":              {state.Admin, s.users},
		"POST /api/users":             {state.Admin, s.addUser},
		"PUT /api/users":              {state.Admin, s.setRole},
		"DELETE /api/users":           {state.Admin, s.deleteUser},
		"PUT /api/password":           {state.Viewer, s.setPassword},
		"DELETE /api/people":          {state.Admin, s.deletePerson},
		"GET /api/domain":             {state.Admin, s.domain},
		"PUT /api/domain":             {state.Admin, s.setDomain},
		"POST /api/domain/test":       {state.Admin, s.testDomain},
	}
}

// common adds headers that every answer needs and refuses requests that another site has caused.
func (s *Server) common(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameSite(r) {
			reply(w, http.StatusForbidden, say.T("The request came from another site"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func sameSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
	default:
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true // not a browser
	}
	u, err := url.Parse(o)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// failure is an error whose text is shown to the person.
type failure struct {
	code int
	text say.Text
}

func (f failure) Error() string { return f.text.String() }
func (f failure) Unwrap() error { return f.text }

func fail(t say.Text) error { return failure{http.StatusBadRequest, t} }

// answer is the JSON of an error: English for programs, and the parts for the page, which may show another language.
func answer(t say.Text) map[string]any { return map[string]any{"error": t.String(), "say": t} }

func reply(w http.ResponseWriter, code int, t say.Text) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(answer(t))
}

func send(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	return json.NewEncoder(w).Encode(v)
}

func read(r *http.Request, v any) error {
	if t := r.Header.Get("Content-Type"); !strings.HasPrefix(t, "application/json") {
		return fail(say.T("The request must be JSON"))
	}
	d := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil && err != io.EOF {
		return fail(say.T("Cannot read the request: {0}", err.Error()))
	}
	return nil
}

var notAllowed = say.T("You are not allowed to do this")

var rank = map[string]int{state.Viewer: 1, state.Editor: 2, state.Admin: 3}

// guard lets a request through only for a logged-in user with at least the given role.
func (s *Server) guard(role string, f func(http.ResponseWriter, *http.Request, *session) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := s.current(r)
		if u == nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusUnauthorized)
			a := answer(say.T("Please log in"))
			d := s.State.Get()
			a["setup"], a["domain"] = len(d.Users) == 0, d.AD.On
			json.NewEncoder(w).Encode(a)
			return
		}
		if rank[u.role] < rank[role] {
			reply(w, http.StatusForbidden, notAllowed)
			return
		}
		if err := f(w, r, u); err != nil {
			var p failure
			if errors.As(err, &p) {
				reply(w, p.code, p.text)
				return
			}
			if r.Context().Err() == nil {
				log.Printf("web: %s %s: %v", r.Method, r.URL.Path, err)
			}
			if store.Lost(err) {
				reply(w, databaseOff.code, databaseOff.text)
				return
			}
			reply(w, http.StatusInternalServerError, say.T("Error: {0}", err.Error()))
		}
	}
}

func (s *Server) audit(r *http.Request, u *session, format string, a ...any) {
	log.Printf("audit: user=%s ip=%s "+format, append([]any{u.User, remote(r)}, a...)...)
}

func remote(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, u *session) error {
	out := map[string]any{"user": u.User, "role": u.role, "zone": s.Loc.String(), "version": s.Version}
	if d := s.State.Get(); u.Domain != "" {
		out["domain"], out["until"], out["groups"] = u.Domain, u.Born+d.AD.Lasts().Milliseconds(), u.Groups
		if p := d.Person(u.User); p != nil {
			out["display"] = p.Display
		}
	}
	return send(w, out)
}

/* ---------- servers ---------- */

type hostRow struct {
	IP       string   `json:"ip"`
	Name     string   `json:"name"`
	Group    int      `json:"group"` // 0: none
	Hostname string   `json:"hostname"`
	App      string   `json:"app"`
	Apps     []string `json:"apps"`
	Last     int64    `json:"last"`
	Silent   string   `json:"silent"`   // when to tell that it is silent: off, or minutes; empty: after Patience
	Patience int      `json:"patience"` // 0: never, -1: not known yet
}

func (s *Server) hosts(w http.ResponseWriter, r *http.Request, u *session) error {
	rows := map[string]*hostRow{}
	get := func(ip string) *hostRow {
		if rows[ip] == nil {
			rows[ip] = &hostRow{IP: ip, Apps: []string{}}
		}
		return rows[ip]
	}
	for _, k := range s.Hub.Known() {
		h := get(k.Host)
		h.Apps = append(h.Apps, k.App)
		if k.Last > h.Last {
			h.Last = k.Last
			if k.Hostname != "" && k.Hostname != k.Host {
				h.Hostname = k.Hostname
			}
		}
	}
	d := s.State.Get()
	for ip, x := range d.Hosts {
		h := get(ip)
		h.Name, h.Group, h.App, h.Silent = x.Name, x.Group, x.App, x.Silent
	}
	patience := s.Alerts.Patience()
	list := make([]*hostRow, 0, len(rows))
	for _, h := range rows {
		h.Patience = patience[h.IP]
		list = append(list, h)
	}
	slices.SortFunc(list, func(a, b *hostRow) int { return compareIP(a.IP, b.IP) })
	return send(w, map[string]any{"hosts": list, "groups": d.Groups, "look": s.State.Look()})
}

func compareIP(a, b string) int {
	x, y := net.ParseIP(a), net.ParseIP(b)
	if x != nil && y != nil {
		return slices.Compare(x.To16(), y.To16())
	}
	return strings.Compare(a, b)
}

func (s *Server) setHost(w http.ResponseWriter, r *http.Request, u *session) error {
	var q struct {
		IP, Name, App, Silent string
		Group                 *int // nothing: stays as it is
	}
	if err := read(r, &q); err != nil {
		return err
	}
	if net.ParseIP(q.IP) == nil {
		return fail(say.T("This is not an IP address"))
	}
	if len(q.Name) > 200 || len(q.App) > 200 || strings.ContainsFunc(q.Name+q.App, unicode.IsControl) || strings.Contains(q.App, "|") {
		return fail(say.T("The name is too long or has a character that is not allowed"))
	}
	if n, err := strconv.Atoi(q.Silent); q.Silent != "" && q.Silent != "off" && (err != nil || n < 2 || n > 7*24*60) {
		return fail(say.T("The time without logs must be between 2 minutes and 7 days"))
	}
	h := state.Host{Name: q.Name, App: q.App, Silent: q.Silent}
	err := s.State.Update(func(d *state.Data) error {
		if h.Group = d.Hosts[q.IP].Group; q.Group != nil {
			h.Group = *q.Group
		}
		return d.SetHost(q.IP, h)
	})
	if err != nil {
		return fail(say.From(err))
	}
	s.audit(r, u, "server %s: name=%q application=%q silent=%q group=%d", q.IP, h.Name, h.App, h.Silent, h.Group)
	return send(w, map[string]bool{"ok": true})
}

// move puts servers into a group, or takes them out of their groups with the number 0.
func (s *Server) move(w http.ResponseWriter, r *http.Request, u *session) error {
	var q struct {
		IPs   []string
		Group int
	}
	if err := read(r, &q); err != nil {
		return err
	}
	for _, ip := range q.IPs {
		if net.ParseIP(ip) == nil {
			return fail(say.T("This is not an IP address"))
		}
	}
	err := s.State.Update(func(d *state.Data) error {
		for _, ip := range q.IPs {
			h := d.Hosts[ip]
			h.Group = q.Group
			if err := d.SetHost(ip, h); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fail(say.From(err))
	}
	name := "Other"
	if i := slices.IndexFunc(s.State.Get().Groups, func(g state.Group) bool { return g.No == q.Group }); i >= 0 {
		name = s.State.Get().Groups[i].Name
	}
	s.audit(r, u, "group %q gets %d servers: %s", name, len(q.IPs), strings.Join(q.IPs, " "))
	return send(w, map[string]bool{"ok": true})
}

func (s *Server) setGroups(w http.ResponseWriter, r *http.Request, u *session) error {
	var q struct{ Groups []state.Group }
	if err := read(r, &q); err != nil {
		return err
	}
	if err := s.State.Update(func(d *state.Data) error { return d.SetGroups(q.Groups) }); err != nil {
		return fail(say.From(err))
	}
	list := s.State.Get().Groups
	b, _ := json.Marshal(list)
	s.audit(r, u, "groups changed: %s", b)
	return send(w, map[string]any{"groups": list})
}

/* ---------- retention ---------- */

type ruleRow struct {
	store.Rule
	HotBytes     int64 `json:"hot_bytes"`
	ArchiveBytes int64 `json:"archive_bytes"`
}

func (s *Server) retention(w http.ResponseWriter, r *http.Request, u *session) error {
	rules := s.State.Get().Rules
	rows := make([]ruleRow, len(rules))
	at := map[uint16]int{}
	for i, x := range rules {
		rows[i].Rule = x
		at[x.ID] = i
	}
	out := map[string]any{"rules": rows, "db": false}
	if s.Writer.Ready() {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		parts, err := s.Keeper.Parts(ctx)
		if err != nil {
			return err
		}
		for _, p := range parts { // logs of a deleted exception count for the default
			x := &rows[at[p.Policy]]
			if p.Archive {
				x.ArchiveBytes += p.Bytes
			} else {
				x.HotBytes += p.Bytes
			}
		}
		disks, err := s.Keeper.Disks(ctx)
		if err != nil {
			return err
		}
		out["disks"], out["db"] = disks, true
	}
	return send(w, out)
}

type rulesRequest struct {
	Rules []store.Rule `json:"rules"`
}

type preview struct {
	DeleteRows   int64 `json:"delete_rows"`
	DeleteBytes  int64 `json:"delete_bytes"`
	DeleteTo     int64 `json:"delete_to"` // unix ms, logs before this moment go
	ArchiveBytes int64 `json:"archive_bytes"`
}

// preview says what saving the rules would delete right away.
func (s *Server) preview(ctx context.Context, rules []store.Rule) (p preview, err error) {
	if err := store.CheckRules(rules); err != nil {
		return p, fail(say.From(err))
	}
	if !s.Writer.Ready() {
		return p, failure{http.StatusServiceUnavailable, say.T("The database is off, so there is no way to count what would be deleted. Try again when it is back.")}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	parts, err := s.Keeper.Parts(ctx)
	if err != nil {
		return p, err
	}
	now := time.Now()
	oldMove, oldDrop := store.Plan(parts, s.State.Get().Rules, now, s.Loc)
	move, drop := store.Plan(parts, rules, now, s.Loc)
	for _, x := range drop {
		if !slices.Contains(oldDrop, x) {
			p.DeleteRows += x.Rows
			p.DeleteBytes += x.Bytes
			p.DeleteTo = max(p.DeleteTo, x.End(s.Loc).UnixMilli())
		}
	}
	for _, x := range move {
		if !slices.Contains(oldMove, x) {
			p.ArchiveBytes += x.Bytes
		}
	}
	return p, nil
}

func (s *Server) previewRetention(w http.ResponseWriter, r *http.Request, u *session) error {
	var q rulesRequest
	if err := read(r, &q); err != nil {
		return err
	}
	p, err := s.preview(r.Context(), q.Rules)
	if err != nil {
		return err
	}
	return send(w, p)
}

func (s *Server) setRetention(w http.ResponseWriter, r *http.Request, u *session) error {
	var q rulesRequest
	if err := read(r, &q); err != nil {
		return err
	}
	p, err := s.preview(r.Context(), q.Rules)
	if err != nil {
		return err
	}
	if err := s.State.Update(func(d *state.Data) error { return d.SetRules(q.Rules) }); err != nil {
		return fail(say.From(err))
	}
	b, _ := json.Marshal(s.State.Get().Rules)
	s.audit(r, u, "retention changed, deletes %d records now: %s", p.DeleteRows, b)
	s.Keeper.Wake()
	return send(w, map[string]bool{"ok": true})
}

/* ---------- state of the system ---------- */

func (s *Server) status(w http.ResponseWriter, r *http.Request, u *session) error {
	db := s.Writer.State()
	files, size, full, qerr := s.Writer.Q.Stats()
	early, busy, failed := s.Keeper.Notes()
	out := map[string]any{
		"db_ok": db.OK, "db_alive": db.Alive, "db_version": db.Version,
		"queue_files": files, "queue_bytes": size, "queue_full": full,
		"rate": s.Rate(), "lines": s.Intake.Lines.Load(), "stored": s.Writer.Stored.Load(),
		"dropped": s.Intake.Dropped.Load(), "udp_dropped": s.Intake.KernelDrops(), "cut": s.Intake.Cut.Load(),
		"conns": s.Intake.Conns.Load(), "watchers": s.Hub.Watchers(),
		"uptime_ms": time.Since(s.Started).Milliseconds(), "version": s.Version,
		"early": early, "archiving": busy, "retention_error": failed, "indexed": s.Keeper.Indexed(),
		"alerts": s.Alerts.Open(), "channels": s.Notify.Status(),
	}
	if !db.OK {
		out["db_error"] = db.Error
	}
	if s.State.Get().AD.On {
		out["domain"] = s.Domain.State()
	}
	if errors.Is(qerr, queue.ErrSpace) {
		out["queue_error"] = say.T("the disk is nearly full")
	} else if qerr != nil {
		out["queue_error"] = say.From(qerr)
	}
	if s.Writer.Ready() {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if d, err := s.Keeper.Disks(ctx); err == nil {
			out["disks"] = d
		}
	}
	return send(w, out)
}
