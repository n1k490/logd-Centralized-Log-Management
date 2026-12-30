package ad

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"logd/internal/ldap"
	"logd/internal/say"
)

// Person is somebody who has logged in with the domain.
type Person struct {
	Name    string   // nika@corp.example.ge, always in small letters
	Display string   // the name for people
	Groups  []string // the groups of the settings that he is in, written like there
}

// Wrong is the error for a wrong name or password. It counts as an attempt to guess, all other errors do not.
var Wrong error = wrong{}

type wrong struct{}

func (w wrong) Error() string { return w.Unwrap().Error() }
func (wrong) Unwrap() error   { return say.T("Wrong user name or password") }

// Down means that the domain could not be asked. It says nothing about the person.
type Down struct{ say.Text }

func (d Down) Unwrap() error { return d.Text }

// Wait is how long nobody can try the name again.
type Wait time.Duration

func (w Wait) Error() string { return w.Unwrap().Error() }
func (w Wait) Unwrap() error {
	return say.T("Too many wrong passwords for this account. Try again in {0} min., otherwise the domain could lock it.", int((time.Duration(w)+time.Minute-1)/time.Minute))
}

// Client asks the domain controllers. The zero value is ready.
type Client struct {
	// Find looks for the domain controllers of a domain; nil: DNS.
	Find func(ctx context.Context, domain string) ([]string, error)
	// Connect opens a connection; nil: TCP.
	Connect func(ctx context.Context, network, address string) (net.Conn, error)

	mu    sync.Mutex
	bad   map[string]time.Time // controllers that did not answer, and when
	tries map[string]*tries    // wrong passwords, by account
	lock  *Lock
	state State
}

// State tells whether the domain can be asked.
type State struct {
	Good  int64     `json:"good"`            // the last time that a controller has answered, unix ms
	Bad   int64     `json:"bad"`             // the last time that none has
	Error *say.Text `json:"error,omitempty"` // why; only if it was the last time
}

func (c *Client) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

const (
	forget   = 2 * time.Minute  // so long a controller that did not answer comes last
	oneTry   = 10 * time.Second // for one controller
	allTries = 25 * time.Second
)

// Login checks a name and a password. If the person is in none of the groups, Groups is empty.
func (c *Client) Login(ctx context.Context, s *Settings, name, password string) (*Person, error) {
	l, err := c.login(ctx, s, name, password)
	if err != nil {
		return nil, c.note(err)
	}
	defer l.Close()
	p, _, err := l.person(s, name)
	return p, c.note(err)
}

// note remembers whether the domain could be asked. A test does not count, its settings may be others.
func (c *Client) note(err error) error {
	var d Down
	var w Wait
	c.mu.Lock()
	defer c.mu.Unlock()
	switch now := time.Now().UnixMilli(); {
	case errors.As(err, &d):
		c.state.Bad, c.state.Error = now, &d.Text
	case !errors.As(err, &w):
		c.state.Good, c.state.Error = now, nil
	}
	return err
}

// login finds a controller that answers, and logs in there. Only if one cannot be asked the next one is tried: a wrong password must not
// be tried again, because the domain counts the attempts.
func (c *Client) login(ctx context.Context, s *Settings, name, password string) (*login, error) {
	bind, account, err := bindName(s, name)
	if err != nil || password == "" { // without a password it would be an anonymous login, and the domain would call it a success
		return nil, Wrong
	}
	// Even if the browser goes away meanwhile: a password that was sent must be counted here as it is counted in the domain.
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), allTries)
	servers, err := c.servers(ctx, s)
	if err != nil {
		stop()
		return nil, Down{say.From(err)}
	}
	if err := c.take(ctx, account); err != nil {
		stop()
		return nil, err
	}
	var first error
	for _, server := range servers {
		one, cancel := context.WithTimeout(ctx, oneTry)
		l, err := c.dial(one, s, server, nil)
		if err == nil {
			if err = l.Bind(bind, password); err == nil {
				err = l.root()
			}
			if err == nil {
				l.OnClose = func() { cancel(); stop() }
				c.answered(server)
				c.done(account, right, l.lockout())
				return l, nil
			}
			l.Close()
		}
		cancel()
		var e *ldap.Error
		if errors.As(err, &e) && e.Code == ldap.InvalidCredentials {
			c.answered(server)
			stop()
			if err = refused(e.Text); err == Wrong {
				c.done(account, guess, nil)
			} else { // the password was right, or it does not matter any more
				c.done(account, neither, nil)
			}
			return nil, err
		}
		if first == nil {
			first = explain(server, err)
		}
		c.failed(server)
		if ctx.Err() != nil {
			break
		}
	}
	stop()
	c.done(account, neither, nil)
	return nil, Down{say.From(first)}
}

/* ---------- a test for the administrator ---------- */

// Report is what a test of the settings has found out.
type Report struct {
	Servers []*Probe  `json:"servers"`
	Error   *say.Text `json:"error"` // why the domain or the person cannot be asked

	Person  string   `json:"person"`
	Display string   `json:"display"`
	Groups  []string `json:"groups"`  // all groups of the person
	Because []string `json:"because"` // the groups of the settings that he is in
	Role    string   `json:"role"`
	Missing []string `json:"missing"` // groups of the settings that do not exist
	Lock    *Lock    `json:"lock"`
}

// Probe is a look at one controller.
type Probe struct {
	Name  string       `json:"name"`
	TLS   string       `json:"tls"` // version; empty: not encrypted
	Cert  *Certificate `json:"cert"`
	Error *say.Text    `json:"error"`
}

const maxProbes = 12

// Test looks at every controller. With a name and a password it also logs in and tells who this is, which groups he has and which role
// he would get.
func (c *Client) Test(ctx context.Context, s *Settings, name, password string) *Report {
	r := &Report{Servers: []*Probe{}, Groups: []string{}, Because: []string{}, Missing: []string{}}
	bad := func(err error) *Report {
		t := say.From(err)
		r.Error = &t
		return r
	}
	servers, err := c.servers(ctx, s)
	if err != nil {
		return bad(err)
	}
	r.Servers = make([]*Probe, min(len(servers), maxProbes))
	var all sync.WaitGroup
	for i := range r.Servers {
		all.Add(1)
		go func() {
			defer all.Done()
			r.Servers[i] = c.probe(ctx, s, servers[i])
		}()
	}
	all.Wait()
	one := s.Clone() // the login goes to one that has just answered
	one.Servers = nil
	for i, p := range r.Servers {
		if p.Error == nil {
			one.Servers = append(one.Servers, servers[i])
		}
	}
	if name == "" || len(one.Servers) == 0 {
		return r
	}
	l, err := c.login(ctx, &one, name, password)
	if err != nil {
		return bad(err)
	}
	defer l.Close()
	p, missing, err := l.person(s, name)
	if err != nil {
		return bad(err)
	}
	r.Person, r.Display, r.Because, r.Missing = p.Name, p.Display, p.Groups, append(r.Missing, missing...)
	r.Role = s.Role(p.Groups)
	r.Lock = l.lockout()
	if r.Groups, err = l.names(); err != nil {
		return bad(err)
	}
	if err := l.signers(r.Servers); err != nil {
		return bad(err)
	}
	return r
}

// probe connects to one controller and asks which domain it belongs to. Everybody may ask that.
func (c *Client) probe(ctx context.Context, s *Settings, server string) *Probe {
	ctx, cancel := context.WithTimeout(ctx, oneTry)
	defer cancel()
	p := &Probe{Name: server}
	l, err := c.dial(ctx, s, server, p)
	if err == nil {
		defer l.Close()
		err = l.root()
	}
	if err == nil && s.Domain != "" && !strings.EqualFold(l.domain(), s.Domain) {
		err = say.T("This controller belongs to the domain {0}", l.domain())
	}
	if err != nil {
		t := say.From(explain(server, err))
		p.Error = &t
	}
	return p
}

/* ---------- connection ---------- */

type login struct {
	*ldap.Conn
	base   string // DC=corp,DC=example,DC=ge
	config string // CN=Configuration,...
	sids   map[string]bool
	list   []string // the person and all groups, as the controller says
}

func (c *Client) dial(ctx context.Context, s *Settings, server string, p *Probe) (*login, error) {
	host, port, err := s.address(server)
	if err != nil {
		return nil, err
	}
	conf, err := s.tls(host, p)
	if err != nil {
		return nil, err
	}
	connect := c.Connect
	if connect == nil {
		connect = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}
	n, err := connect(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	l, err := ldap.Open(ctx, n, s.Security, conf)
	if err != nil {
		return nil, err
	}
	if t, ok := l.State(); ok && p != nil {
		p.TLS = tls.VersionName(t.Version)
	}
	return &login{Conn: l, sids: map[string]bool{}}, nil
}

// root reads what the controller says about itself and about the login.
func (l *login) root() error {
	list, err := l.Search("", ldap.Base, ldap.Has("objectClass"), 1, "defaultNamingContext", "configurationNamingContext", "tokenGroups")
	if err != nil {
		return err
	}
	if len(list) == 1 {
		l.base, l.config = list[0].Text("defaultNamingContext"), list[0].Text("configurationNamingContext")
		l.add(list[0].Values["tokenGroups"])
	}
	if l.base == "" || l.config == "" {
		return say.T("This is not Active Directory")
	}
	return nil
}

// domain makes corp.example.ge out of DC=corp,DC=example,DC=ge.
func (l *login) domain() string {
	var out []string
	for _, p := range strings.Split(l.base, ",") {
		if k, v, ok := strings.Cut(p, "="); ok && strings.EqualFold(strings.TrimSpace(k), "DC") {
			out = append(out, v)
		}
	}
	return strings.Join(out, ".")
}

func (l *login) add(list [][]byte) {
	for _, b := range list {
		if s := sid(b); s != "" && !l.sids[s] {
			l.sids[s] = true
			l.list = append(l.list, s)
		}
	}
}

// servers returns the domain controllers in the order in which they are tried.
func (c *Client) servers(ctx context.Context, s *Settings) ([]string, error) {
	list := s.Servers
	if len(list) == 0 {
		find := c.Find
		if find == nil {
			find = lookup
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var err error
		if list, err = find(ctx, s.Domain); err != nil || len(list) == 0 {
			return nil, say.T("DNS does not know the domain controllers of {0}. Write their names in the settings.", s.Domain)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	good, bad := []string{}, []string{}
	for _, x := range list {
		if time.Since(c.bad[x]) < forget {
			bad = append(bad, x)
		} else {
			good = append(good, x)
		}
	}
	return append(good, bad...), nil
}

func lookup(ctx context.Context, domain string) (out []string, err error) {
	_, list, err := net.DefaultResolver.LookupSRV(ctx, "ldap", "tcp", "dc._msdcs."+domain)
	for _, x := range list {
		out = append(out, strings.TrimSuffix(x.Target, "."))
	}
	return out, err
}

func (c *Client) failed(server string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bad == nil {
		c.bad = map[string]time.Time{}
	}
	c.bad[server] = time.Now()
}

func (c *Client) answered(server string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.bad, server)
}

/* ---------- no account may get locked from here ---------- */

// Lock is what the domain does with wrong passwords.
type Lock struct {
	After   int `json:"after"`   // it locks an account after so many; 0: never
	Minutes int `json:"minutes"` // and forgets them after so much time without another one
	Allowed int `json:"allowed"` // logd stops after so many
}

// tries are the attempts for one account.
type tries struct {
	wrong int
	last  time.Time     // of the last wrong one
	open  int           // those that wait for the answer of the domain
	next  chan struct{} // is closed when one of them has it
}

// limits is how many wrong passwords are sent to the domain, and how long they count.
func (l *Lock) limits() (int, time.Duration) {
	if l == nil { // nobody has logged in yet, so it is not known
		return 3, 30 * time.Minute
	}
	window := time.Duration(max(1, min(l.Minutes, 24*60))) * time.Minute
	switch {
	case l.After == 0:
		return 10, 15 * time.Minute
	case l.After < 5:
		return max(1, l.After-1), window
	}
	return min(l.After-2, 5), window // people also make mistakes somewhere else
}

// take allows an attempt, or says how long to wait. An attempt that has no answer yet could be a wrong one, so with many at the same
// time the others wait for it.
func (c *Client) take(ctx context.Context, account string) error {
	for {
		c.mu.Lock()
		allowed, window := c.lock.limits()
		now := time.Now()
		if c.tries == nil {
			c.tries = map[string]*tries{}
		}
		for k, t := range c.tries {
			if now.Sub(t.last) >= window {
				if t.wrong = 0; t.open == 0 {
					delete(c.tries, k)
				}
			}
		}
		t := c.tries[account]
		if t == nil {
			t = &tries{next: make(chan struct{})}
			c.tries[account] = t
		}
		if t.wrong >= allowed {
			c.mu.Unlock()
			return Wait(t.last.Add(window).Sub(now))
		}
		if t.wrong+t.open < allowed {
			t.open++
			c.mu.Unlock()
			return nil
		}
		next := t.next
		c.mu.Unlock()
		select {
		case <-next:
		case <-ctx.Done():
			return Down{say.T("There was no answer in time")}
		}
	}
}

const (
	right   = iota // all wrong ones are forgotten, as in the domain
	guess          // wrong
	neither        // the domain has not looked at the password, or it does not count it
)

// done ends an attempt.
func (c *Client) done(account string, how int, l *Lock) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.tries[account]
	t.open--
	switch how {
	case right:
		t.wrong = 0
	case guess:
		t.wrong, t.last = t.wrong+1, time.Now()
	}
	close(t.next)
	t.next = make(chan struct{})
	if t.open == 0 && t.wrong == 0 {
		delete(c.tries, account)
	}
	if l != nil {
		c.lock = l
	}
}

// lockout reads the rule of the domain. nil: it does not tell.
func (l *login) lockout() *Lock {
	list, err := l.Search(l.base, ldap.Base, ldap.Has("objectClass"), 1, "lockoutThreshold", "lockOutObservationWindow")
	if err != nil || len(list) != 1 {
		return nil
	}
	after, err := strconv.Atoi(list[0].Text("lockoutThreshold"))
	if err != nil || after < 0 {
		return nil
	}
	window, err := strconv.ParseInt(list[0].Text("lockOutObservationWindow"), 10, 64) // negative, in units of 100 ns
	if err != nil {
		return nil
	}
	x := &Lock{After: after, Minutes: int(max(-window, 0) / 600_000_000)}
	x.Allowed, _ = x.limits()
	return x
}

/* ---------- who it is ---------- */

// bindName makes the name for the controller out of what somebody has written: nika, nika@corp.example.ge or CORP\nika.
// account is the same for all ways to write it.
func bindName(s *Settings, name string) (bind, account string, err error) {
	n := strings.TrimSpace(name)
	if n == "" || !utf8.ValidString(n) || utf8.RuneCountInString(n) > 256 || strings.ContainsFunc(n, unicode.IsControl) || strings.ContainsAny(n, `"/[]:;|=,+*?<>`) {
		return "", "", Wrong
	}
	domain, user, windows := strings.Cut(n, `\`)
	if !windows {
		user, domain, _ = strings.Cut(n, "@")
	}
	if user == "" || strings.ContainsAny(user+domain, `@\`) || domain == "" && n != user {
		return "", "", Wrong
	}
	if domain == "" {
		n += "@" + s.Domain
	}
	return n, strings.ToLower(user), nil
}

// person asks who has logged in, and in which groups of the settings he is. missing are those that do not exist.
func (l *login) person(s *Settings, typed string) (p *Person, missing []string, err error) {
	who, _ := l.WhoAmI() // u:CORP\nika
	domain, account, _ := strings.Cut(strings.TrimPrefix(who, "u:"), `\`)
	me, err := l.me(account)
	if err != nil {
		return nil, nil, l.failed(err)
	}
	p = &Person{Groups: []string{}}
	switch {
	case me != nil:
		p.Name = me.Text("sAMAccountName") + "@" + s.Domain
		if p.Display = me.Text("displayName"); p.Display == "" {
			p.Display = me.Text("cn")
		}
	case account != "": // from another domain that this one trusts
		p.Name = account + "@" + domain
	default:
		return nil, nil, Down{say.T("The domain controller does not say who has logged in")}
	}
	p.Name = strings.ToLower(p.Name)
	if p.Display == "" {
		p.Display = strings.TrimSpace(typed)
	}
	of, err := l.sidsOf(s.Groups)
	if err != nil {
		return nil, nil, l.failed(err)
	}
	for i, g := range s.Groups {
		if of[i] == "" {
			missing = append(missing, g.Name)
		} else if l.sids[of[i]] {
			p.Groups = append(p.Groups, g.Name)
		}
	}
	return p, missing, nil
}

func (l *login) failed(err error) error { return Down{say.From(explain(l.domain(), err))} }

var isPerson = ldap.Is("objectCategory", "person")

// me finds the entry of the person who has logged in. Its SID must be one of this login, so it cannot be somebody else.
func (l *login) me(account string) (*ldap.Entry, error) {
	names := []string{"sAMAccountName", "displayName", "cn", "objectSid"}
	if len(l.list) == 0 { // the controller does not tell the groups of the login, so they come from the entry
		if account == "" {
			return nil, nil
		}
		list, err := l.Search(l.base, ldap.Tree, ldap.And(isPerson, ldap.Is("sAMAccountName", account)), 2, names...)
		if err != nil || len(list) != 1 {
			return nil, err
		}
		groups, err := l.Search(list[0].DN, ldap.Base, ldap.Has("objectClass"), 1, "tokenGroups")
		if err != nil || len(groups) != 1 {
			return nil, err
		}
		l.add(groups[0].Values["tokenGroups"])
		return &list[0], nil
	}
	var mine []string
	for _, s := range l.list {
		if strings.HasPrefix(s, "S-1-5-21-") { // of a domain, not one of those that every Windows has
			mine = append(mine, s)
		}
	}
	for part := range slices.Chunk(mine, 40) {
		list, err := l.Search(l.base, ldap.Tree, ldap.And(isPerson, anySID(part)), 2, names...)
		if err != nil {
			return nil, err
		}
		if len(list) == 1 {
			return &list[0], nil
		}
	}
	return nil, nil
}

func anySID(list []string) ldap.Filter {
	any := make([]ldap.Filter, len(list))
	for i, s := range list {
		any[i] = ldap.Is("objectSid", string(bytesOf(s)))
	}
	return ldap.Or(any...)
}

// sidsOf finds the SIDs of groups by their account names. A group that does not exist has none.
func (l *login) sidsOf(groups []Group) ([]string, error) {
	out := make([]string, len(groups))
	for part := range slices.Chunk(indexes(len(groups)), 40) {
		var any []ldap.Filter
		for _, i := range part {
			switch n := short(groups[i].Name); {
			case sidText.MatchString(strings.ToUpper(n)):
				out[i] = strings.ToUpper(n)
			case isDN(n):
				any = append(any, ldap.Is("distinguishedName", n))
			default:
				any = append(any, ldap.Is("sAMAccountName", n))
			}
		}
		if len(any) == 0 {
			continue
		}
		list, err := l.Search(l.base, ldap.Tree, ldap.And(ldap.Is("objectClass", "group"), ldap.Or(any...)), 100, "sAMAccountName", "objectSid")
		if err != nil {
			return nil, err
		}
		for _, i := range part {
			n := short(groups[i].Name)
			for j := range list {
				if e := &list[j]; out[i] == "" && (strings.EqualFold(e.Text("sAMAccountName"), n) || strings.EqualFold(e.DN, n)) {
					out[i] = sid([]byte(e.Text("objectSid")))
				}
			}
		}
	}
	return out, nil
}

// short takes the domain away from CORP\group.
func short(name string) string {
	if _, n, ok := strings.Cut(name, `\`); ok && !isDN(name) {
		return n
	}
	return name
}

func isDN(s string) bool {
	return len(s) > 3 && strings.EqualFold(s[:3], "cn=") && strings.Contains(s, ",")
}

func indexes(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// names returns the names of all groups of the login.
func (l *login) names() ([]string, error) {
	out := []string{}
	for part := range slices.Chunk(l.list, 40) {
		list, err := l.Search(l.base, ldap.Tree, ldap.And(ldap.Is("objectClass", "group"), anySID(part)), 100, "sAMAccountName")
		if err != nil {
			return nil, l.failed(err)
		}
		for i := range list {
			out = append(out, list[i].Text("sAMAccountName"))
		}
	}
	slices.SortFunc(out, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return out, nil
}
