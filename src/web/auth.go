package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"logd/internal/say"
	"logd/internal/state"
)

const (
	cookieName = "logd"
	idleTime   = 7 * 24 * time.Hour
	wholeTime  = 30 * 24 * time.Hour
)

/* ---------- sessions ---------- */

type session struct {
	User string `json:"u"`
	Salt string `json:"s"` // changes with the password, so a new password ends all sessions
	Born int64  `json:"b"`
	Used int64  `json:"t"`

	// Somebody from the domain has these. Which role he has is looked up every time, so a change of the settings works at once.
	Domain string   `json:"d,omitempty"`
	Groups []string `json:"g,omitempty"` // groups of the settings that he was in when he logged in

	role string
	key  string
}

// sessions are kept in a file, so that a restart does not log everybody out. The file has only hashes of the cookies.
type sessions struct {
	path  string
	mu    sync.Mutex
	list  map[string]*session
	saved time.Time
}

func openSessions(dir string) *sessions {
	s := &sessions{path: filepath.Join(dir, "sessions.json"), list: map[string]*session{}}
	if b, err := os.ReadFile(s.path); err == nil {
		if json.Unmarshal(b, &s.list) != nil || s.list == nil {
			s.list = map[string]*session{}
		}
	}
	return s
}

func (s *sessions) save() { // with the lock held
	now := time.Now()
	for k, x := range s.list {
		if expired(x, now) {
			delete(s.list, k)
		}
	}
	b, err := json.Marshal(s.list)
	if err == nil {
		err = state.WriteFile(s.path, b)
	}
	if err != nil {
		log.Printf("web: sessions: %v", err)
	}
	s.saved = now
}

func expired(x *session, now time.Time) bool {
	return now.Sub(time.UnixMilli(x.Used)) > idleTime || now.Sub(time.UnixMilli(x.Born)) > wholeTime
}

func keyOf(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func saltOf(u *state.User) string { return hex.EncodeToString(u.Salt[:min(4, len(u.Salt))]) }

func (s *sessions) create(x session) string {
	b := make([]byte, 32)
	rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	x.Born = time.Now().UnixMilli()
	x.Used = x.Born
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list[keyOf(token)] = &x
	s.save()
	return token
}

// enter begins the session of somebody whose password was right.
func (s *Server) enter(w http.ResponseWriter, x session, lasts time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.sessions.create(x), Path: "/", HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteStrictMode, MaxAge: int(lasts.Seconds())})
}

func (s *sessions) remove(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.list, key)
	s.save()
}

// find returns a copy of the session, or nil.
func (s *sessions) find(token string) *session {
	key := keyOf(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.list[key]
	now := time.Now()
	if x == nil || expired(x, now) {
		return nil
	}
	x.Used = now.UnixMilli()
	if now.Sub(s.saved) > 10*time.Minute {
		s.save()
	}
	c := *x
	c.key = key
	return &c
}

// current finds the logged-in user of a request. The role always comes from the settings, so a change works at once.
func (s *Server) current(r *http.Request) *session {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil
	}
	x := s.sessions.find(c.Value)
	if x == nil || !s.valid(x) {
		return nil
	}
	return x
}

func (s *Server) valid(x *session) bool {
	d := s.State.Get()
	if x.Domain != "" {
		p := d.Person(x.User)
		if p == nil || p.Key != x.Salt || !d.AD.On || d.AD.Domain != x.Domain || time.Since(time.UnixMilli(x.Born)) > d.AD.Lasts() {
			return false
		}
		x.role = d.AD.Role(x.Groups)
		return x.role != ""
	}
	u := d.User(x.User)
	if u == nil || saltOf(u) != x.Salt {
		return false
	}
	x.role = u.Role
	return true
}

/* ---------- login ---------- */

// limiter slows down guessing: after 5 wrong passwords an address has to wait, longer every time.
type limiter struct {
	mu   sync.Mutex
	list map[string]*tries
}

type tries struct {
	n     int
	until time.Time
}

func (l *limiter) wait(who string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t := l.list[who]; t != nil {
		return time.Until(t.until)
	}
	return 0
}

func (l *limiter) failed(who string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.list == nil {
		l.list = map[string]*tries{}
	}
	for k, t := range l.list {
		if now.Sub(t.until) > time.Hour {
			delete(l.list, k)
		}
	}
	t := l.list[who]
	if t == nil {
		t = &tries{}
		l.list[who] = t
	}
	t.n++
	t.until = now
	if t.n >= 5 {
		t.until = now.Add(min(30*time.Second<<min(t.n-5, 5), 15*time.Minute))
	}
}

func (l *limiter) ok(who string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.list, who)
}

// one IPv6 user has a whole /64 of addresses
func group(ip string) string {
	if a, err := netip.ParseAddr(ip); err == nil && a.Unmap().Is6() {
		if p, err := a.WithZone("").Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var q struct{ User, Password string }
	if err := read(r, &q); err != nil {
		reply(w, http.StatusBadRequest, say.From(err))
		return
	}
	who := group(remote(r))
	if d := s.limit.wait(who); d > 0 {
		reply(w, http.StatusTooManyRequests, tooMany(d))
		return
	}
	d := s.State.Get()
	if len(d.Users) == 0 {
		reply(w, http.StatusUnauthorized, say.T("There is no user yet. Run this on the server: logd passwd NAME admin"))
		return
	}
	var u *state.User
	if !d.AD.On || !strings.ContainsAny(q.User, `@\`) { // nika@corp.example.ge is always somebody from the domain
		select {
		case s.hashing <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		u = d.Check(q.User, q.Password)
		<-s.hashing
	}
	if u == nil && d.AD.On {
		s.domainLogin(w, r, &d.AD, q.User, q.Password)
		return
	}
	if u == nil {
		s.limit.failed(who)
		log.Printf("auth: failed login ip=%s user=%q", remote(r), q.User)
		reply(w, http.StatusUnauthorized, say.T("Wrong user name or password"))
		return
	}
	s.limit.ok(who)
	s.enter(w, session{User: u.Name, Salt: saltOf(u)}, wholeTime)
	log.Printf("auth: login ip=%s user=%s", remote(r), u.Name)
	now := time.Now().UnixMilli()
	name := u.Name
	if err := s.State.Update(func(d *state.Data) error {
		if u := d.User(name); u != nil {
			u.Last = now
		}
		return nil
	}); err != nil {
		log.Printf("web: %v", err)
	}
	send(w, map[string]bool{"ok": true})
}

func tooMany(d time.Duration) say.Text {
	return say.T("Too many wrong attempts. Try again in {0} min.", int((d+time.Minute-1)/time.Minute))
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.sessions.remove(keyOf(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	send(w, map[string]bool{"ok": true})
}

/* ---------- users ---------- */

func (s *Server) users(w http.ResponseWriter, r *http.Request, u *session) error {
	type row struct {
		Name string `json:"name"`
		Role string `json:"role"`
		Last int64  `json:"last"`
	}
	d, list := s.State.Get(), []row{}
	for _, x := range d.Users {
		list = append(list, row{x.Name, x.Role, x.Last})
	}
	return send(w, map[string]any{"users": list, "people": people(d), "domain": d.AD.On})
}

// change runs f on the settings and turns its error into an answer. The log says what was done.
func (s *Server) change(w http.ResponseWriter, r *http.Request, u *session, f func(*state.Data) error, what string, a ...any) error {
	if err := s.State.Update(f); err != nil {
		return fail(say.From(err))
	}
	s.audit(r, u, what, a...)
	return send(w, map[string]bool{"ok": true})
}

type userRequest struct{ Name, Password, Role string }

func (s *Server) addUser(w http.ResponseWriter, r *http.Request, u *session) error {
	var q userRequest
	if err := read(r, &q); err != nil {
		return err
	}
	if s.State.Get().User(q.Name) != nil {
		return fail(say.T("This user already exists"))
	}
	return s.change(w, r, u, func(d *state.Data) error { return d.SetPassword(q.Name, q.Role, q.Password) }, "added user %q with role %q", q.Name, q.Role)
}

func (s *Server) setRole(w http.ResponseWriter, r *http.Request, u *session) error {
	var q userRequest
	if err := read(r, &q); err != nil {
		return err
	}
	return s.change(w, r, u, func(d *state.Data) error { return d.SetRole(q.Name, q.Role) }, "gave user %q the role %q", q.Name, q.Role)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request, u *session) error {
	var q userRequest
	if err := read(r, &q); err != nil {
		return err
	}
	if strings.EqualFold(q.Name, u.User) {
		return fail(say.T("You cannot delete yourself"))
	}
	return s.change(w, r, u, func(d *state.Data) error { return d.DeleteUser(q.Name) }, "deleted user %q", q.Name)
}

// Everybody may change the own password, an administrator every password.
func (s *Server) setPassword(w http.ResponseWriter, r *http.Request, u *session) error {
	var q struct{ Name, Old, Password string }
	if err := read(r, &q); err != nil {
		return err
	}
	own := strings.EqualFold(q.Name, u.User)
	if !own && u.role != state.Admin {
		return failure{http.StatusForbidden, notAllowed}
	}
	d := s.State.Get()
	if d.Person(q.Name) != nil {
		return fail(say.T("This password belongs to the domain. It is changed in Windows."))
	}
	if d.User(q.Name) == nil {
		return fail(say.T("There is no such user"))
	}
	if own {
		who := group(remote(r))
		if t := s.limit.wait(who); t > 0 {
			return failure{http.StatusTooManyRequests, tooMany(t)}
		}
		s.hashing <- struct{}{}
		ok := d.Check(q.Name, q.Old) != nil
		<-s.hashing
		if !ok {
			s.limit.failed(who)
			return fail(say.T("The current password is wrong"))
		}
	}
	if err := s.State.Update(func(d *state.Data) error { return d.SetPassword(q.Name, "", q.Password) }); err != nil {
		return fail(say.From(err))
	}
	s.audit(r, u, "changed the password of %q", q.Name)
	if own { // the old sessions have ended, this browser stays logged in
		x := s.State.Get().User(q.Name)
		s.enter(w, session{User: x.Name, Salt: saltOf(x)}, wholeTime)
	}
	return send(w, map[string]bool{"ok": true})
}
