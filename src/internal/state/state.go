// Package state keeps what people set in the web interface: users, retention rules and names of servers.
// Everything is one small JSON file that is replaced as a whole.
package state

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"

	"logd/internal/ad"
	"logd/internal/fault"
	"logd/internal/notify"
	"logd/internal/say"
	"logd/internal/store"
	"logd/internal/watch"
)

const (
	Admin  = "admin"  // everything
	Editor = "editor" // may change rules and names
	Viewer = "viewer" // may only look

	MinPassword = 10
	iterations  = 600000 // PBKDF2-SHA256, the OWASP recommendation
)

type User struct {
	Name string `json:"name"`
	Role string `json:"role"`
	Salt []byte `json:"salt"`
	Hash []byte `json:"hash"`
	Iter int    `json:"iter"`
	Last int64  `json:"last,omitempty"` // last login, unix ms
}

// Person is somebody who has logged in with the domain. The domain knows the password and the groups.
type Person struct {
	Name    string   `json:"name"` // nika@corp.example.ge, so it is never the name of a user
	Display string   `json:"display,omitempty"`
	Groups  []string `json:"groups"` // of the settings, as they were at the last login
	Last    int64    `json:"last"`
	Key     string   `json:"key"` // new for everybody who comes for the first time; the sessions of somebody who was deleted end with it
}

// Group is a group of servers. The pages show the groups in the order of the list, and after them the servers that have none.
type Group struct {
	No   int    `json:"no"` // is never used again, so that a link or an alert cannot mean another group later
	Name string `json:"name"`
}

type Host struct {
	Name   string `json:"name,omitempty"`
	Group  int    `json:"group,omitempty"`  // 0: none
	App    string `json:"app,omitempty"`    // for devices that do not name themselves
	Silent string `json:"silent,omitempty"` // when to tell that it sends no logs: off, or minutes; empty: logd decides
}

// Saved is a search that somebody wants to use again.
type Saved struct {
	Name  string `json:"name"`
	Query string `json:"query"` // as in the address of the page
}

type Data struct {
	Users    []User             `json:"users"`
	Rules    []store.Rule       `json:"rules"`
	NextRule uint16             `json:"next_rule"`
	Hosts    map[string]Host    `json:"hosts"`
	Saved    map[string][]Saved `json:"saved,omitempty"` // by user

	Groups    []Group `json:"groups"`
	NextGroup int     `json:"next_group"`

	Exceptions    []fault.Exception `json:"exceptions,omitempty"` // errors that nobody wants to hear about
	NextException int               `json:"next_exception,omitempty"`
	Watch         watch.Settings    `json:"watch"`
	Notify        notify.Settings   `json:"notify"`

	AD     ad.Settings `json:"ad"`
	People []Person    `json:"people,omitempty"`

	grouped map[string]int // server: its group
	look    string         // changes with every name and group
}

// Store reads and writes the file. The command line and the running service may use it at the same time.
type Store struct {
	path     string
	OnChange func(*Data) // called after every change, also after one from outside

	mu   sync.RWMutex
	d    *Data
	seen os.FileInfo
}

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "state.json")}
	return s, s.load()
}

func fresh() *Data {
	return &Data{Rules: []store.Rule{{ID: store.DefaultRule, Hot: 7, Unit: "d", Archive: 90}}, NextRule: 2, Hosts: map[string]Host{}, Groups: []Group{{1, "Linux"}, {2, "Windows"}, {3, "Network"}}, NextGroup: 4, NextException: 1, Watch: watch.Default(), Notify: notify.Default(), AD: ad.Default()}
}

func (s *Store) load() error {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.d = fresh()
		s.d.arrange()
		return nil
	}
	if err != nil {
		return err
	}
	d := fresh()
	d.Rules = nil
	if err := json.Unmarshal(b, d); err != nil {
		return fmt.Errorf("%s is damaged (%v); the version before the last change is %s.old", s.path, err, s.path)
	}
	if err := store.CheckRules(d.Rules); err != nil {
		return fmt.Errorf("%s: %w", s.path, err)
	}
	if d.Hosts == nil {
		d.Hosts = map[string]Host{}
	}
	d.arrange()
	s.d = d
	s.seen, _ = os.Stat(s.path)
	return nil
}

// Get returns the current data. It must not be changed.
func (s *Store) Get() *Data {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.d
}

// Refresh reads the file again if another process has changed it.
func (s *Store) Refresh() error {
	st, err := os.Stat(s.path)
	if err != nil {
		return nil // not written yet
	}
	s.mu.Lock()
	same := s.seen != nil && os.SameFile(st, s.seen) && st.ModTime().Equal(s.seen.ModTime()) && st.Size() == s.seen.Size()
	if !same {
		err = s.load()
	}
	d := s.d
	s.mu.Unlock()
	if !same && err == nil && s.OnChange != nil {
		s.OnChange(d)
	}
	return err
}

// Update changes the data and writes it. If f returns an error nothing is changed.
func (s *Store) Update(f func(*Data) error) error {
	lock, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	own(lock.Name(), filepath.Dir(s.path))
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if err := s.Refresh(); err != nil {
		return err
	}
	s.mu.Lock()
	c := s.d.clone()
	if err := f(c); err != nil {
		s.mu.Unlock()
		return err
	}
	c.arrange()
	if err := s.write(c); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("cannot save: %w", err)
	}
	s.d = c
	s.mu.Unlock()
	if s.OnChange != nil {
		s.OnChange(c)
	}
	return nil
}

func (d *Data) clone() *Data {
	c := *d
	c.Users, c.Rules, c.Hosts = slices.Clone(d.Users), slices.Clone(d.Rules), make(map[string]Host, len(d.Hosts))
	for k, v := range d.Hosts {
		c.Hosts[k] = v
	}
	c.Saved = make(map[string][]Saved, len(d.Saved))
	for k, v := range d.Saved {
		c.Saved[k] = slices.Clone(v)
	}
	c.Groups = slices.Clone(d.Groups)
	c.Exceptions, c.Watch.Texts, c.Watch.Silent.Skip, c.Notify = slices.Clone(d.Exceptions), slices.Clone(d.Watch.Texts), slices.Clone(d.Watch.Silent.Skip), d.Notify.Clone()
	c.AD, c.People = d.AD.Clone(), slices.Clone(d.People) // the groups of a person are only replaced as a whole
	return &c
}

func (s *Store) write(d *Data) error {
	b, err := json.MarshalIndent(d, "", " ")
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(s.path); err == nil {
		if err := WriteFile(s.path+".old", old); err != nil {
			return err
		}
	}
	if err := WriteFile(s.path, append(b, '\n')); err != nil {
		return err
	}
	s.seen, _ = os.Stat(s.path)
	return nil
}

// WriteFile replaces a file so that a crash leaves either the old or the new content. The owner of the directory becomes the owner.
func WriteFile(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err := own(tmp, filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// own gives a file to the owner of its directory: the command line runs as root, the service does not.
func own(path, dir string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if o, ok := st.Sys().(*syscall.Stat_t); ok {
		return os.Chown(path, int(o.Uid), int(o.Gid))
	}
	return nil
}

/* ---------- users ---------- */

var userName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,39}$`)

func hash(password string, salt []byte, iter int) []byte {
	k, err := pbkdf2.Key(sha256.New, password, salt, iter, 32)
	if err != nil {
		panic(err) // only for impossible key sizes
	}
	return k
}

func (d *Data) User(name string) *User {
	for i := range d.Users {
		if strings.EqualFold(d.Users[i].Name, name) {
			return &d.Users[i]
		}
	}
	return nil
}

// SetPassword creates the user or changes the password. role may be empty for an existing user.
func (d *Data) SetPassword(name, role, password string) error {
	if !userName.MatchString(name) {
		return say.T("A user name can only have Latin letters, digits, dots, _ and -, at most 40 characters")
	}
	if n := utf8.RuneCountInString(password); n < MinPassword || len(password) > 1000 {
		return say.T("The password needs at least {0} characters", MinPassword)
	}
	if strings.EqualFold(password, name) {
		return say.T("The password must not be the same as the name")
	}
	u := d.User(name)
	if u == nil {
		if err := checkRole(role); err != nil {
			return err
		}
		d.Users = append(d.Users, User{Name: name, Role: role})
		u = &d.Users[len(d.Users)-1]
	} else if role != "" {
		if err := d.SetRole(name, role); err != nil {
			return err
		}
	}
	u.Salt = make([]byte, 16)
	rand.Read(u.Salt)
	u.Iter = iterations
	u.Hash = hash(password, u.Salt, u.Iter)
	return nil
}

func checkRole(r string) error {
	if r != Admin && r != Editor && r != Viewer {
		return say.T("The role must be admin, editor or viewer")
	}
	return nil
}

func (d *Data) SetRole(name, role string) error {
	if err := checkRole(role); err != nil {
		return err
	}
	u := d.User(name)
	if u == nil {
		return say.T("There is no such user")
	}
	old := u.Role
	u.Role = role
	if d.admins() == 0 {
		u.Role = old
		return say.T("At least one administrator must remain")
	}
	return nil
}

func (d *Data) admins() (n int) {
	for _, u := range d.Users {
		if u.Role == Admin {
			n++
		}
	}
	return n
}

func (d *Data) DeleteUser(name string) error {
	u := d.User(name)
	if u == nil {
		return say.T("There is no such user")
	}
	if u.Role == Admin && d.admins() == 1 {
		return say.T("At least one administrator must remain")
	}
	delete(d.Saved, u.Name)
	d.Users = slices.DeleteFunc(d.Users, func(x User) bool { return strings.EqualFold(x.Name, name) })
	return nil
}

/* ---------- people of the domain ---------- */

func (d *Data) Person(name string) *Person {
	for i := range d.People {
		if strings.EqualFold(d.People[i].Name, name) {
			return &d.People[i]
		}
	}
	return nil
}

// Welcome writes down that somebody has logged in with the domain.
func (d *Data) Welcome(name, display string, groups []string, now int64) *Person {
	p := d.Person(name)
	if p == nil {
		k := make([]byte, 8)
		rand.Read(k)
		d.People = append(d.People, Person{Name: name, Key: hex.EncodeToString(k)})
		p = &d.People[len(d.People)-1]
	}
	p.Display, p.Groups, p.Last = display, slices.Clone(groups), now
	return p
}

// DeletePerson ends the sessions of somebody and forgets his searches. If the domain allows it he can come again.
func (d *Data) DeletePerson(name string) error {
	p := d.Person(name)
	if p == nil {
		return say.T("There is no such user")
	}
	delete(d.Saved, p.Name)
	d.People = slices.DeleteFunc(d.People, func(x Person) bool { return strings.EqualFold(x.Name, name) })
	return nil
}

func (d *Data) SetAD(s ad.Settings) error {
	if err := s.Check(); err != nil {
		return err
	}
	s = s.Clone()
	s.Servers, s.Groups = append([]string{}, s.Servers...), append([]ad.Group{}, s.Groups...) // never null for the page
	d.AD = s
	return nil
}

/* ---------- searches ---------- */

const maxSaved = 100

// owner returns the name under which the searches of somebody are kept.
func (d *Data) owner(name string) string {
	if u := d.User(name); u != nil {
		return u.Name
	}
	if p := d.Person(name); p != nil {
		return p.Name
	}
	return ""
}

// SaveSearch keeps a search of a user. One with the same name is replaced.
func (d *Data) SaveSearch(user string, s Saved) error {
	name := d.owner(user)
	if name == "" {
		return say.T("There is no such user")
	}
	if s.Name = strings.TrimSpace(s.Name); s.Name == "" || utf8.RuneCountInString(s.Name) > 80 || strings.ContainsFunc(s.Name, unicode.IsControl) {
		return say.T("The search needs a name with at most 80 characters")
	}
	if len(s.Query) > 8000 {
		return say.T("The text is too long")
	}
	l := d.Saved[name]
	if i := slices.IndexFunc(l, func(x Saved) bool { return x.Name == s.Name }); i >= 0 {
		l[i] = s
		return nil
	}
	if len(l) >= maxSaved {
		return say.T("There can be at most {0} saved searches", maxSaved)
	}
	d.Saved[name] = append(l, s)
	slices.SortFunc(d.Saved[name], func(a, b Saved) int { return strings.Compare(a.Name, b.Name) })
	return nil
}

func (d *Data) DeleteSearch(user, name string) {
	if o := d.owner(user); o != "" {
		d.Saved[o] = slices.DeleteFunc(d.Saved[o], func(x Saved) bool { return x.Name == name })
	}
}

var dummy = User{Salt: make([]byte, 16), Hash: make([]byte, 32), Iter: iterations}

// Check tells whether the password is right. An unknown name takes just as long as a wrong password.
func (d *Data) Check(name, password string) *User {
	u := d.User(name)
	x := u
	if x == nil {
		x = &dummy
	}
	ok := subtle.ConstantTimeCompare(hash(password, x.Salt, x.Iter), x.Hash) == 1
	if u == nil || !ok {
		return nil
	}
	return u
}

/* ---------- groups of servers ---------- */

const maxGroups = 100

// Grouped returns the group of every server that has one. It must not be changed.
func (s *Store) Grouped() map[string]int { return s.Get().grouped }

// Look is another text after every change of a name or a group, so that the pages know when to ask for them again.
func (s *Store) Look() string { return s.Get().look }

// arrange must be called when the data has changed.
func (d *Data) arrange() {
	d.grouped = map[string]int{}
	h := fnv.New64a()
	fmt.Fprintf(h, "%q", d.Groups)
	for _, ip := range slices.Sorted(maps.Keys(d.Hosts)) {
		x := d.Hosts[ip]
		if x.Group != 0 {
			d.grouped[ip] = x.Group
		}
		if x.Group != 0 || x.Name != "" {
			fmt.Fprintf(h, "%q %q %d", ip, x.Name, x.Group)
		}
	}
	d.look = strconv.FormatUint(h.Sum64(), 36)
}

// SetHost changes what is known about a server. One without anything special needs no place in the list.
func (d *Data) SetHost(ip string, h Host) error {
	if h.Group != 0 && !slices.ContainsFunc(d.Groups, func(g Group) bool { return g.No == h.Group }) {
		return say.T("This group does not exist any more")
	}
	if h == (Host{}) {
		delete(d.Hosts, ip)
	} else {
		d.Hosts[ip] = h
	}
	return nil
}

// SetGroups replaces the list of groups. New ones (number 0) get a number. The servers of a group that is gone have none any more.
func (d *Data) SetGroups(list []Group) error {
	if len(list) > maxGroups {
		return say.T("There can be at most {0} groups", maxGroups)
	}
	list = append([]Group{}, list...) // never null for the page
	numbers, names := map[int]bool{}, map[string]bool{"other": true}
	for i := range list {
		g := &list[i]
		g.Name = strings.TrimSpace(g.Name)
		if g.Name == "" || utf8.RuneCountInString(g.Name) > 40 || strings.ContainsFunc(g.Name, unicode.IsControl) {
			return say.T("A group needs a name with at most 40 characters")
		}
		if low := strings.ToLower(g.Name); names[low] {
			return say.T("There are two groups with the name {0}", g.Name)
		} else {
			names[low] = true
		}
		if g.No == 0 {
			g.No = max(1, d.NextGroup)
			d.NextGroup = g.No + 1
		} else if !slices.ContainsFunc(d.Groups, func(o Group) bool { return o.No == g.No }) {
			return say.T("This group does not exist any more")
		}
		if numbers[g.No] {
			return say.T("There are two groups with the name {0}", g.Name)
		}
		numbers[g.No] = true
	}
	for _, old := range d.Groups {
		if numbers[old.No] {
			continue
		}
		for _, r := range d.Watch.Texts { // it would never come again, and nobody would notice
			if q, err := url.ParseQuery(r.Query); err == nil && slices.Contains(q["src"], "@"+strconv.Itoa(old.No)) {
				return say.T("The alert {0} is about the group {1}. Change or delete the alert first.", r.Name, old.Name)
			}
		}
	}
	d.Groups = list
	for ip, h := range d.Hosts {
		if h.Group != 0 && !numbers[h.Group] {
			h.Group = 0
			d.SetHost(ip, h)
		}
	}
	return nil
}

/* ---------- rules ---------- */

// SetRules replaces the rules. New ones (id 0) get a number that was never used before,
// because the stored logs remember the number of their rule.
func (d *Data) SetRules(list []store.Rule) error {
	list = slices.Clone(list)
	if err := store.CheckRules(list); err != nil {
		return err
	}
	known := map[uint16]store.Rule{}
	for _, r := range d.Rules {
		known[r.ID] = r
	}
	for i, r := range list {
		if old, ok := known[r.ID]; r.ID != 0 && ok && old.Host == r.Host && old.App == r.App {
			continue
		}
		if d.NextRule == 0 || d.NextRule == 65535 {
			return say.T("There are no numbers left for new rules")
		}
		list[i].ID = d.NextRule
		d.NextRule++
	}
	d.Rules = list
	return nil
}

/* ---------- errors and alerts ---------- */

const maxExceptions = 500

// AddException saves a new exception. The same one again only gets the new time and note.
func (d *Data) AddException(x fault.Exception) (fault.Exception, error) {
	if err := x.Check(); err != nil {
		return x, err
	}
	same := func(y fault.Exception) bool {
		return y.Kind == x.Kind && y.Text == x.Text && y.Regex == x.Regex && y.Host == x.Host && y.App == x.App
	}
	if i := slices.IndexFunc(d.Exceptions, same); i >= 0 {
		x.No = d.Exceptions[i].No
		d.Exceptions[i] = x
		return x, nil
	}
	if len(d.Exceptions) >= maxExceptions {
		return x, say.T("There can be at most {0} exceptions", maxExceptions)
	}
	x.No = max(1, d.NextException)
	d.NextException = x.No + 1
	d.Exceptions = append(d.Exceptions, x)
	return x, nil
}

func (d *Data) DeleteException(no int) {
	d.Exceptions = slices.DeleteFunc(d.Exceptions, func(x fault.Exception) bool { return x.No == no })
}

// SetWatch replaces the settings of the alerts. New rules get a number that was never used before.
func (d *Data) SetWatch(s watch.Settings) error {
	if err := s.Check(); err != nil {
		return err
	}
	s.NextText = max(1, d.Watch.NextText)
	s.Texts, s.Silent.Skip = append([]watch.Rule{}, s.Texts...), append([]watch.Key{}, s.Silent.Skip...) // never null for the page
	for i, r := range s.Texts {
		if r.No == 0 || !slices.ContainsFunc(d.Watch.Texts, func(o watch.Rule) bool { return o.No == r.No }) {
			s.Texts[i].No = s.NextText
			s.NextText++
		}
	}
	d.Watch = s
	return nil
}
