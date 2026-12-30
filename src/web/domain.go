package web

import (
	"cmp"
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"logd/internal/ad"
	"logd/internal/say"
	"logd/internal/state"
)

const asks = 8 // so many people at once can wait for the domain

// ask waits for a free place among those who talk to the domain. If it returns false the browser has gone away.
func (s *Server) ask(ctx context.Context) bool {
	select {
	case s.asking <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// domainLogin lets somebody in with the name and the password of the domain.
func (s *Server) domainLogin(w http.ResponseWriter, r *http.Request, a *ad.Settings, name, password string) {
	if !s.ask(r.Context()) {
		return
	}
	p, err := s.Domain.Login(r.Context(), a, name, password)
	<-s.asking
	ip := remote(r)
	var down ad.Down
	var wait ad.Wait
	switch {
	case err == ad.Wrong:
		s.limit.failed(group(ip))
		log.Printf("auth: failed login ip=%s user=%q", ip, name)
		reply(w, http.StatusUnauthorized, say.From(err))
		return
	case errors.As(err, &wait):
		log.Printf("auth: refused login ip=%s user=%q: too many wrong passwords for this account of the domain", ip, name)
		reply(w, http.StatusTooManyRequests, say.From(err))
		return
	case errors.As(err, &down): // the reason is for the administrator, not for everybody who opens the page
		log.Printf("auth: the domain cannot be asked: %v", err)
		reply(w, http.StatusServiceUnavailable, say.T("The domain cannot be asked now. Users that were created in logd itself can still log in."))
		return
	case err != nil: // the password was right, but the account may not log in
		log.Printf("auth: refused login ip=%s user=%q: %v", ip, name, err)
		reply(w, http.StatusForbidden, say.From(err))
		return
	}
	role := a.Role(p.Groups)
	if role == "" {
		log.Printf("auth: refused login ip=%s user=%q: in none of the groups", ip, p.Name)
		reply(w, http.StatusForbidden, say.T("Your password is right, but you are in none of the groups that may use logd"))
		return
	}
	key := ""
	err = s.State.Update(func(d *state.Data) error {
		key = d.Welcome(p.Name, p.Display, p.Groups, time.Now().UnixMilli()).Key
		return nil
	})
	if err != nil { // for example a full disk: then it is good if at least those who are known can come in
		log.Printf("web: %v", err)
		x := s.State.Get().Person(p.Name)
		if x == nil {
			reply(w, http.StatusInternalServerError, say.T("Error: {0}", err.Error()))
			return
		}
		key = x.Key
	}
	s.limit.ok(group(ip))
	s.enter(w, session{User: p.Name, Salt: key, Domain: a.Domain, Groups: p.Groups}, a.Lasts())
	log.Printf("auth: login ip=%s user=%s role=%s groups=%q", ip, p.Name, role, p.Groups)
	send(w, map[string]bool{"ok": true})
}

/* ---------- settings ---------- */

func (s *Server) domain(w http.ResponseWriter, r *http.Request, u *session) error {
	return send(w, map[string]any{"settings": s.State.Get().AD, "state": s.Domain.State()})
}

func (s *Server) setDomain(w http.ResponseWriter, r *http.Request, u *session) error {
	q := ad.Default()
	if err := read(r, &q); err != nil {
		return err
	}
	if err := q.Check(); err != nil {
		return fail(say.From(err))
	}
	if u.Domain != "" && (!q.On || q.Domain != u.Domain || q.Role(u.Groups) != state.Admin) {
		return fail(say.T("With these settings you would not be an administrator any more. Log in as a local administrator to save them."))
	}
	return s.change(w, r, u, func(d *state.Data) error { return d.SetAD(q) }, "domain login: on=%v domain=%q controllers=%q security=%s any_certificate=%v hours=%d groups=%q", q.On, q.Domain, q.Servers, q.Security, q.Trust, q.Hours, q.Groups)
}

// testDomain tries settings that are not saved yet. The name and the password are only used for this.
func (s *Server) testDomain(w http.ResponseWriter, r *http.Request, u *session) error {
	q := struct {
		Settings       ad.Settings
		User, Password string
	}{Settings: ad.Default()}
	if err := read(r, &q); err != nil {
		return err
	}
	q.Settings.On = false // what is missing does not matter for a test
	if err := q.Settings.Check(); err != nil {
		return fail(say.From(err))
	}
	if q.Settings.Domain == "" {
		return fail(say.T("Write the full name of the domain, like corp.example.ge"))
	}
	if !s.ask(r.Context()) {
		return nil
	}
	defer func() { <-s.asking }()
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	x := s.Domain.Test(ctx, &q.Settings, q.User, q.Password)
	if q.User != "" {
		s.audit(r, u, "domain login tested: domain=%q user=%q found=%q role=%s", q.Settings.Domain, q.User, x.Person, x.Role)
	}
	return send(w, x)
}

/* ---------- people of the domain ---------- */

type personRow struct {
	Name    string   `json:"name"`
	Display string   `json:"display"`
	Role    string   `json:"role"` // empty: he cannot come in any more
	Groups  []string `json:"groups"`
	Last    int64    `json:"last"`
}

func people(d *state.Data) []personRow {
	list := []personRow{}
	for _, x := range d.People {
		p := personRow{Name: x.Name, Display: x.Display, Groups: append([]string{}, x.Groups...), Last: x.Last}
		if d.AD.On {
			p.Role = d.AD.Role(x.Groups)
		}
		list = append(list, p)
	}
	slices.SortFunc(list, func(a, b personRow) int { return cmp.Compare(b.Last, a.Last) })
	return list
}

func (s *Server) deletePerson(w http.ResponseWriter, r *http.Request, u *session) error {
	var q struct{ Name string }
	if err := read(r, &q); err != nil {
		return err
	}
	if strings.EqualFold(q.Name, u.User) {
		return fail(say.T("You cannot delete yourself"))
	}
	return s.change(w, r, u, func(d *state.Data) error { return d.DeletePerson(q.Name) }, "deleted %q of the domain", q.Name)
}
