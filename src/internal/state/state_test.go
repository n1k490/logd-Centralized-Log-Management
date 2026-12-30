package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"logd/internal/store"
)

func TestUsers(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	add := func(name, role, pass string) error {
		return s.Update(func(d *Data) error { return d.SetPassword(name, role, pass) })
	}
	for _, c := range [][3]string{{"nika", "admin", "short"}, {"ნიკა", "admin", "long enough 1"}, {"nika", "boss", "long enough 1"}, {"longenough1", "admin", "LongEnough1"}} {
		if add(c[0], c[1], c[2]) == nil {
			t.Errorf("%v must be refused", c)
		}
	}
	if err := add("nika", Admin, "სწორი პაროლი 1"); err != nil {
		t.Fatal(err)
	}
	if err := add("op", Viewer, "another pass 2"); err != nil {
		t.Fatal(err)
	}
	d := s.Get()
	if d.Check("nika", "სწორი პაროლი 1") == nil || d.Check("NIKA", "სწორი პაროლი 1") == nil {
		t.Error("the right password must work, the name in any case")
	}
	if d.Check("nika", "wrong") != nil || d.Check("nobody", "wrong") != nil || d.Check("op", "სწორი პაროლი 1") != nil {
		t.Error("a wrong password must not work")
	}
	if s.Update(func(d *Data) error { return d.DeleteUser("nika") }) == nil || s.Update(func(d *Data) error { return d.SetRole("nika", Viewer) }) == nil {
		t.Error("the last administrator must stay")
	}
	if s.Get().User("nika").Role != Admin {
		t.Error("a failed change must not leave traces")
	}
	st, _ := os.Stat(filepath.Join(dir, "state.json"))
	if st.Mode().Perm() != 0o600 {
		t.Error("others can read the file:", st.Mode())
	}
	// a second process changes the password
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := s2.Update(func(d *Data) error { return d.SetPassword("op", "", "changed pass 3") }); err != nil {
		t.Fatal(err)
	}
	changed := false
	s.OnChange = func(*Data) { changed = true }
	if err := s.Refresh(); err != nil || !changed || s.Get().Check("op", "changed pass 3") == nil {
		t.Error("the change of the other process is not seen", err)
	}
	if err := s.Update(func(d *Data) error { return d.DeleteUser("op") }); err != nil || len(s.Get().Users) != 1 {
		t.Error(err)
	}
}

func TestRules(t *testing.T) {
	s, _ := Open(t.TempDir())
	set := func(r ...store.Rule) error {
		return s.Update(func(d *Data) error {
			return d.SetRules(append([]store.Rule{{ID: 1, Hot: 7, Unit: "d", Archive: 90}}, r...))
		})
	}
	if err := set(store.Rule{App: "nginx", Hot: 24, Unit: "h"}, store.Rule{Host: "a", Hot: 3, Unit: "d"}); err != nil {
		t.Fatal(err)
	}
	r := s.Get().Rules
	if r[1].ID != 2 || r[2].ID != 3 {
		t.Errorf("%+v", r)
	}
	// the number of a deleted rule is never given to another one
	set(r[1])
	set(r[1], store.Rule{App: "x", Hot: 1, Unit: "d"})
	if r = s.Get().Rules; r[1].ID != 2 || r[2].ID != 4 {
		t.Errorf("%+v", r)
	}
	// the same number with another scope is another rule
	set(store.Rule{ID: 2, App: "other", Hot: 1, Unit: "d"})
	if r = s.Get().Rules; r[1].ID != 5 {
		t.Errorf("%+v", r)
	}
}

func TestDamagedFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"users":[`), 0o600)
	if _, err := Open(dir); err == nil {
		t.Error("a damaged file must not be replaced silently")
	}
}

// People of the domain are not users: they have no password here, and their searches are their own.
func TestPeople(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a := s.Get().AD; a.On || a.Security != "tls" || a.Hours != 12 {
		t.Errorf("%+v", a)
	}
	do := func(f func(*Data) error) error { return s.Update(f) }
	if err := do(func(d *Data) error { return d.SetPassword("nika", Admin, "long enough 1") }); err != nil {
		t.Fatal(err)
	}
	const who = "nika@corp.example.ge"
	if do(func(d *Data) error { return d.SaveSearch(who, Saved{Name: "x"}) }) == nil {
		t.Error("somebody who was never here has a search")
	}
	groups := []string{"logd-admins"}
	key := ""
	do(func(d *Data) error { key = d.Welcome(who, "Nika G.", groups, 5).Key; return nil })
	groups[0] = "changed outside"
	before := s.Get()
	do(func(d *Data) error {
		if k := d.Welcome("NIKA@corp.example.ge", "Nika Gela", []string{"a", "b"}, 7).Key; k != key || key == "" {
			t.Error("a new key for somebody who is known")
		}
		return d.SaveSearch(who, Saved{Name: "mine", Query: "q=a"})
	})
	if p := before.Person(who); p.Groups[0] != "logd-admins" || p.Last != 5 || len(before.Saved) != 0 {
		t.Errorf("the data from before has changed: %+v", p)
	}
	do(func(d *Data) error { return d.SaveSearch("nika", Saved{Name: "local"}) })
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := s2.Get()
	if p := d.Person(who); len(d.People) != 1 || p.Display != "Nika Gela" || len(p.Groups) != 2 || p.Last != 7 || p.Key != key {
		t.Errorf("%+v", d.People)
	}
	if len(d.Saved[who]) != 1 || len(d.Saved["nika"]) != 1 || d.User(who) != nil || d.Check(who, "") != nil {
		t.Errorf("%+v", d.Saved)
	}
	if do(func(d *Data) error { return d.DeletePerson("nika") }) == nil {
		t.Error("a user was deleted as a person of the domain")
	}
	if err := do(func(d *Data) error { return d.DeletePerson(who) }); err != nil || s.Get().Person(who) != nil || s.Get().Saved[who] != nil || len(s.Get().Saved["nika"]) != 1 {
		t.Error(err, s.Get().Saved)
	}
	do(func(d *Data) error {
		if d.Welcome(who, "", nil, 9).Key == key {
			t.Error("the old key came back, and with it the old sessions")
		}
		return nil
	})
	if do(func(d *Data) error { a := d.AD; a.On = true; return d.SetAD(a) }) == nil || s.Get().AD.On {
		t.Error("switched on without a domain")
	}
}

// The file of an older version knows nothing about the domain.
func TestOlderFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"users":[],"rules":[{"id":1,"host":"","app":"","hot":3,"unit":"d","archive":0}],"next_rule":2,"hosts":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := s.Get()
	if d.AD.On || d.AD.Hours != 12 || d.AD.Security != "tls" || d.AD.Groups == nil || d.Rules[0].Hot != 3 || !d.Watch.Errors.On || d.Notify.Script.On {
		t.Errorf("%+v", d)
	}
}
