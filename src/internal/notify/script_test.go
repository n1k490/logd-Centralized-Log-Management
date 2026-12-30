package notify

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"logd/internal/say"
	"logd/internal/watch"
)

func scriptSender(t *testing.T, files map[string]string) (*Sender, *Settings, string) {
	dir := t.TempDir()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	set := Default()
	set.Base, set.Script.On = "https://10.0.0.5:8443", true
	x := New()
	x.Settings, x.Loc, x.Scripts = func() Settings { return set }, time.FixedZone("", 4*3600), dir
	x.Name = func(ip string) string { return map[string]string{"10.0.0.1": "app-1"}[ip] }
	x.Words = func(string) say.Words { return nil }
	return x, &set, dir
}

func TestScriptClock(t *testing.T) {
	x, set, _ := scriptSender(t, map[string]string{"zone.sh": "#!/bin/sh\necho \"$TZ $(date +%z)\"\n"})
	loc, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		t.Skip(err)
	}
	x.Loc, set.Script.File = loc, "zone.sh"
	if o, err := x.Test(context.Background(), ByScript, *set); err != nil || o != "Asia/Tbilisi +0400" {
		t.Errorf("%q %v", o, err)
	}
}

func (x *Sender) turnScript(set Settings) Status { // like Run, but without waiting
	x.scripts(context.Background(), x.channels[ByScript], set)
	return x.Status()[ByScript]
}

func TestScript(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	x, set, dir := scriptSender(t, map[string]string{
		"write.sh": "#!/bin/bash\n{ for a in \"$@\"; do printf '%s\\0' \"$a\"; done; printf '%s\\0' \"$LOGD_STATE\" \"$LOGD_ERROR\" \"$(cat)\"; } >> " + out + "\necho done\n",
	})
	set.Script.File, set.Script.Args = "write.sh", []string{"{subject}", "{message}", "--to", "a b;$(id) '\"", "{state}/{level}/{number}/{kind}/{ip}/{app}", "{time} {url}", "", "{nothing"}
	if err := set.Check(); err != nil {
		t.Fatal(err)
	}
	a := alert(7, watch.Errors, "10.0.0.1", "pay", say.T("{0} errors in 5 minutes, usually not more than {1}", 420, 12))
	a.Alert.Title = "Payment $(reboot) `id` {url} failed\x00 \"x\"\nsecond line"
	b := a
	b.Over, b.Quiet, b.Alert.End = true, true, a.Alert.Start+600_000
	x.Send([]watch.Change{a, b})
	if s := x.turnScript(*set); s.Waiting != 0 || s.Error != nil || s.OK == 0 {
		t.Fatalf("%+v", s)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Split(string(raw), "\x00")
	want := []string{"[logd] pay, app-1: 420 errors in 5 minutes, usually not more than 12",
		"pay, app-1\n420 errors in 5 minutes, usually not more than 12\nMost often: Payment $(reboot) `id` {url} failed  \"x\" second line\nSince 2026-12-30 11:37\nhttps://10.0.0.5:8443/#/alerts?no=7",
		"--to", "a b;$(id) '\"", "problem/warning/7/errors/10.0.0.1/pay", "2026-12-30 11:37:00 https://10.0.0.5:8443/#/alerts?no=7", "", "{nothing", "problem", "Payment $(reboot) `id` {url} failed  \"x\"\nsecond line"}
	for i, w := range want {
		if f[i] != w {
			t.Errorf("%d: %q\nwant %q", i, f[i], w)
		}
	}
	var j map[string]any
	if err := json.Unmarshal([]byte(f[len(want)]), &j); err != nil || j["number"] != 7.0 || j["state"] != "problem" || j["servers"].([]any)[0] != "10.0.0.1" || j["subject"] != want[0] || j["began"] != float64(a.Alert.Start) {
		t.Error(err, j)
	}
	g := f[len(want)+1:]
	if g[0] != "[logd] Over: pay, app-1" || g[4] != "ok/warning/7/errors/10.0.0.1/pay" || !strings.Contains(g[1], "It is closed after 10 min") || g[8] != "ok" {
		t.Errorf("%q", g)
	}
	if o, err := x.Test(context.Background(), ByScript, *set); err != nil || o != "done" {
		t.Error(o, err)
	}
	raw, _ = os.ReadFile(out)
	if !strings.Contains(string(raw), "\x00test/warning/0/test/") {
		t.Errorf("%q", raw[len(raw)-600:])
	}
	if _, err := os.Stat(filepath.Join(dir, "write.sh")); err != nil {
		t.Error(err)
	}
}

// What a script does wrong must be told, and one alert that it does not take must not keep the others back.
func TestScriptErrors(t *testing.T) {
	old := scriptTime
	scriptTime = 700 * time.Millisecond
	t.Cleanup(func() { scriptTime = old })
	log := filepath.Join(t.TempDir(), "log")
	x, set, dir := scriptSender(t, map[string]string{
		"some.sh":     "#!/bin/sh\necho \"$1\" >> " + log + "\nif [ -e " + log + ".broken ] && [ \"$1\" = 2-problem ]; then echo starting; echo 'no route to the gateway' >&2; exit 3; fi\n",
		"all.sh":      "#!/bin/sh\necho \"$1\" >> " + log + ".all\nexit 1\n",
		"slow.sh":     "#!/bin/sh\necho begins\nsleep 30 & sleep 30\n",
		"behind.sh":   "#!/bin/sh\nsleep 30 &\necho ok\n",
		"windows.sh":  "#!/bin/sh\r\necho x\r\n",
		"none.sh":     "echo without a first line\n",
		"missing.py":  "#!/usr/bin/python9\nprint(1)\n",
		"killed.sh":   "#!/bin/sh\nkill -9 $$\n",
		"loud.sh":     "#!/bin/bash\nfor i in {1..20000}; do echo \"line $i\"; done\n",
		"not.txt":     "x",
		"open.sh":     "#!/bin/sh\n",
		"with space":  "#!/bin/sh\n",
		".hidden.sh":  "#!/bin/sh\n",
		"example.sh~": "#!/bin/sh\n",
	})
	os.Mkdir(filepath.Join(dir, "lib"), 0o755)
	os.Chmod(filepath.Join(dir, "not.txt"), 0o644)
	os.Chmod(filepath.Join(dir, "open.sh"), 0o757)
	set.Script.Args = []string{"{number}-{state}"}
	try := func(file string) (string, string) {
		set.Script.File = file
		o, err := x.Test(context.Background(), ByScript, *set)
		if err != nil {
			return o, err.Error()
		}
		return o, ""
	}
	for file, want := range map[string]string{"slow.sh": "did not end within", "windows.sh": "line ends of Windows", "none.sh": "line ends of Windows", "missing.py": "first line must name", "killed.sh": "signal: killed", "all.sh": "exit 1",
		"not.txt": "chmod 750", "open.sh": "chmod o-w", "gone.sh": "There is no script gone.sh in " + dir, "lib": "not a file", "../x": "may only have", "with space": "may only have"} {
		at := time.Now()
		if _, err := try(file); !strings.Contains(err, want) {
			t.Errorf("%s: %q", file, err)
		}
		if d := time.Since(at); d > 3500*time.Millisecond {
			t.Errorf("%s took %v", file, d)
		}
	}
	at := time.Now()
	if o, err := try("behind.sh"); o != "ok" || err != "" || time.Since(at) > 3500*time.Millisecond {
		t.Errorf("%q %q %v", o, err, time.Since(at))
	}
	if o, err := try("loud.sh"); !strings.HasSuffix(o, "line 20000") || len(o) > scriptWrote || err != "" {
		t.Errorf("%d %q", len(o), err)
	}
	list, err := x.ListScripts()
	if err != nil || len(list) != 12 {
		t.Error(err, len(list), list)
	}
	for _, f := range list {
		if bad := f.Name == "not.txt" || f.Name == "open.sh" || f.Name == "with space"; bad != (f.Problem != nil) {
			t.Errorf("%s: %v", f.Name, f.Problem)
		}
	}

	// the second alert fails: its end waits too, the others go on
	os.WriteFile(log+".broken", nil, 0o644)
	set.Script.File = "some.sh"
	at0 := time.Now().UnixMilli()
	mk := func(no int64, over bool) watch.Change {
		c := alert(no, watch.Silent, "10.0.0.1", "", say.T("No logs for {0} minutes", 17))
		c.Over, c.Alert.Start = over, at0
		if over {
			c.Alert.End = at0 + 60000
		}
		return c
	}
	x.Send([]watch.Change{mk(1, false), mk(2, false), mk(3, false), mk(2, true), mk(1, true)})
	s := x.turnScript(*set)
	if s.Waiting != 2 || !s.Some || s.Error == nil || !strings.HasSuffix(s.Error.String(), "(exit 3): no route to the gateway") {
		t.Errorf("%+v %v", s, s.Error)
	}
	x.Send([]watch.Change{mk(3, true)})
	os.Remove(log + ".broken")
	if s = x.turnScript(*set); s.Waiting != 0 || s.Error != nil || s.Bad != 0 {
		t.Errorf("%+v", s)
	}
	if b, _ := os.ReadFile(log); string(b) != "1-problem\n2-problem\n3-problem\n1-ok\n2-problem\n2-ok\n3-ok\n" {
		t.Errorf("%s", b)
	}

	// if nothing works it stops soon
	set.Script.File = "all.sh"
	for i := range 40 {
		x.Send([]watch.Change{mk(int64(100+i), false)})
	}
	if s = x.turnScript(*set); s.Waiting != 40 || s.Some {
		t.Errorf("%+v", s)
	}
	if b, _ := os.ReadFile(log + ".all"); strings.Count(string(b), "\n") != 1+3 { // one from the test of the errors
		t.Errorf("%q", b)
	}
	set.Script.File = "some.sh"
	for range 2 {
		s = x.turnScript(*set)
	}
	if s.Waiting != 0 {
		t.Errorf("%+v", s)
	}

	for _, bad := range []Script{{On: true}, {On: true, File: "../../bin/sh"}, {On: true, File: "a/b.sh"}, {On: true, File: "x.sh", Args: []string{"{massage}"}}, {On: true, File: "x.sh", Args: []string{"a\nb"}}, {Args: make([]string, 31)}} {
		set.Script = bad
		if set.Check() == nil {
			t.Errorf("%+v must be refused", bad)
		}
	}
	x.Scripts = filepath.Join(dir, "nothing here")
	if l, err := x.ListScripts(); err != nil || len(l) != 0 {
		t.Error(l, err)
	}
}
