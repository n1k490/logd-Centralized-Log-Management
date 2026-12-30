package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"logd/internal/say"
	"logd/internal/watch"
)

// Script is a program of the administrator of the server. It runs for every alert, once when it begins and once when it is over.
//
// It must be in one directory that only root can write to (scripts_dir in the configuration). So whoever may change settings in the
// browser can choose one of these programs, but cannot run any other command on the server.
type Script struct {
	On   bool     `json:"on"`
	File string   `json:"file"` // its name in the directory
	Args []string `json:"args"` // parameters with places like {message}
}

// Places are the names of the values for the parameters. The script also has all of them as variables, like LOGD_MESSAGE.
var Places = []string{"subject", "message", "state", "level", "number", "kind", "server", "ip", "app", "error", "time", "url"}

const (
	scriptWrote = 2000 // bytes of the output that are kept for people
	oneRound    = 20   // alerts in one go, before the queue is looked at again
)

var (
	scriptTime = time.Minute // so long a script may run

	scriptName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	place      = regexp.MustCompile(`\{[a-z]+\}`)
)

func (s *Script) check() error {
	if len(s.Args) > 30 {
		return say.T("A script can have at most {0} parameters", 30)
	}
	for _, a := range s.Args {
		if len(a) > 2000 || strings.ContainsFunc(a, func(r rune) bool { return r < ' ' }) {
			return say.T("The parameter is too long or has a character that is not allowed: {0}", oneLine(a, 60))
		}
		for _, p := range place.FindAllString(a, -1) {
			if s.On && !slices.Contains(Places, p[1:len(p)-1]) {
				return say.T("{0} is not known. There are: {1}", p, "{"+strings.Join(Places, "} {")+"}")
			}
		}
	}
	if s.On && !scriptName.MatchString(s.File) {
		return say.T("Choose a script")
	}
	return nil
}

// ScriptFile is a file in the directory of the scripts.
type ScriptFile struct {
	Name    string    `json:"name"`
	Problem *say.Text `json:"problem"` // why it cannot be used
}

// ListScripts returns what is in the directory, also files that cannot be used, so that people see why.
func (x *Sender) ListScripts() ([]ScriptFile, error) {
	list, err := os.ReadDir(x.Scripts)
	if errors.Is(err, fs.ErrNotExist) {
		return []ScriptFile{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []ScriptFile{}
	for _, e := range list {
		if strings.HasPrefix(e.Name(), ".") || strings.HasSuffix(e.Name(), "~") {
			continue
		}
		f := ScriptFile{Name: e.Name()}
		if err := usable(x.Scripts, e.Name()); err != nil {
			if errors.Is(err, errDirectory) {
				continue
			}
			t := say.From(err)
			f.Problem = &t
		}
		out = append(out, f)
	}
	return out, nil
}

var errDirectory = errors.New("a directory")

// usable tells why a file cannot be run.
func usable(dir, name string) error {
	if !scriptName.MatchString(name) {
		return say.T("The name may only have Latin letters, digits, dots, _ and -")
	}
	path := filepath.Join(dir, name)
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return say.T("There is no script {0} in {1}", name, dir)
	}
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errDirectory
	}
	if !st.Mode().IsRegular() {
		return say.T("It is not a file")
	}
	if d, err := os.Stat(dir); err != nil {
		return err
	} else if st.Mode().Perm()&0o002 != 0 || d.Mode().Perm()&0o002 != 0 {
		return say.T("Everybody on the server can change it, so it is not run. Repair it with: chmod o-w {0}", path)
	}
	if syscall.Access(path, 1) != nil || st.Mode().Perm()&0o111 == 0 {
		return say.T("logd may not run it. Repair it with: chgrp logd {0}; chmod 750 {0}", path)
	}
	return nil
}

// tail keeps the end of what a script writes.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if n := len(t.b) - scriptWrote; n > 0 {
		t.b = slices.Clone(t.b[n:])
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.TrimSpace(strings.ToValidUTF8(string(t.b), "?")) }

// run starts the script and waits for its end. It returns what the script has written.
func (s *Script) run(ctx context.Context, dir string, loc *time.Location, facts map[string]string, input []byte) (string, error) {
	if err := usable(dir, s.File); err != nil {
		if errors.Is(err, errDirectory) {
			err = say.T("It is not a file")
		}
		return "", err
	}
	var pairs []string
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8", "HOME=" + os.TempDir()}
	if z := loc.String(); z != "Local" && z != "" { // so that the clock of the script shows the same as logd
		env = append(env, "TZ="+z)
	}
	for _, k := range Places {
		v := plain(facts[k])
		pairs = append(pairs, "{"+k+"}", v)
		env = append(env, "LOGD_"+strings.ToUpper(k)+"="+v)
	}
	r := strings.NewReplacer(pairs...)
	args := make([]string, len(s.Args))
	for i, a := range s.Args {
		args[i] = r.Replace(a)
	}
	ctx, cancel := context.WithTimeout(ctx, scriptTime)
	defer cancel()
	path := filepath.Join(dir, s.File)
	c := exec.CommandContext(ctx, path, args...)
	out := &tail{}
	c.Dir, c.Env, c.Stdin, c.Stdout, c.Stderr = os.TempDir(), env, bytes.NewReader(input), out, out
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so that everything it has started ends with it
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 2 * time.Second // something in the background may keep the output open
	err := c.Run()
	var code *exec.ExitError
	switch {
	case err == nil || errors.Is(err, exec.ErrWaitDelay) && c.ProcessState.Success():
		return out.String(), nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return out.String(), say.T("The script {0} did not end within {1} seconds", s.File, int(scriptTime/time.Second))
	case errors.As(err, &code) && out.String() == "":
		return "", say.T("The script {0} ended with an error ({1})", s.File, ending(code))
	case errors.As(err, &code):
		return out.String(), say.T("The script {0} ended with an error ({1}): {2}", s.File, ending(code), oneLine(lastLine(out.String()), 300))
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOEXEC):
		return "", say.T("The script {0} cannot start. Its first line must name a program that exists, like #!/bin/bash, and the file must not have the line ends of Windows.", s.File)
	}
	return out.String(), say.T("The script {0} cannot start: {1}", s.File, err.Error())
}

func ending(e *exec.ExitError) string {
	if n := e.ExitCode(); n >= 0 {
		return "exit " + strconv.Itoa(n)
	}
	return e.Error() // signal: killed
}

func lastLine(s string) string { return s[strings.LastIndexByte(s, '\n')+1:] }

// plain takes out what cannot be in a parameter of a program.
func plain(s string) string {
	s = strings.ToValidUTF8(strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' && r != '\t' || r == 0x7f {
			return ' '
		}
		return r
	}, s), "?")
	if r := []rune(s); len(r) > 8000 {
		s = string(r[:8000]) + "…"
	}
	return s
}

// facts are the values of an alert for a script.
func (w writer) facts(c watch.Change) map[string]string {
	a := &c.Alert
	at, state, level := a.Start, "problem", "warning"
	if c.Over {
		at, state = a.End, "ok"
	}
	if a.High() {
		level = "high"
	}
	ips := a.Hosts
	if a.Host != "" {
		ips = []string{a.Host}
	}
	names := make([]string, len(ips))
	for i, ip := range ips {
		names[i] = w.name(ip)
	}
	return map[string]string{
		"subject": w.subject([]watch.Change{c}), "message": strings.TrimSpace(w.plain([]watch.Change{c})), "state": state, "level": level, "number": strconv.FormatInt(a.No, 10), "kind": a.Kind,
		"server": strings.Join(names, ", "), "ip": strings.Join(ips, ", "), "app": a.App, "error": a.Title, "time": time.UnixMilli(at).In(w.loc).Format("2006-01-02 15:04:05"), "url": w.link(a),
	}
}

// input is the same for programs that prefer to read JSON, with a few numbers more.
func input(facts map[string]string, a *watch.Alert) []byte {
	m := map[string]any{}
	for k, v := range facts {
		m[k] = v
	}
	if a != nil {
		m["number"], m["servers"], m["began"], m["ended"], m["count"], m["most"], m["usual"] = a.No, a.Hosts, a.Start, a.End, a.N, a.Peak, a.Usual
		if a.Host != "" {
			m["servers"] = []string{a.Host}
		}
	}
	b, _ := json.Marshal(m)
	return append(b, '\n')
}

// scripts runs the script for what waits. An alert that the script does not take waits for the next time, the others go on.
// The end of an alert never comes before its beginning.
func (x *Sender) scripts(ctx context.Context, c *channel, set Settings) {
	x.mu.Lock()
	list := slices.Clone(c.Wait[:min(oneRound, len(c.Wait))])
	gone := c.gone
	x.mu.Unlock()
	w := writer{words: x.Words(set.Lang), name: x.Name, loc: x.Loc, base: set.Base}
	done, stuck := make([]bool, len(list)), map[int64]bool{}
	var first error
	some, bad := false, 0
	for i, p := range list {
		if ctx.Err() != nil || bad >= 3 { // it is not about a single alert, so the rest would fail too
			break
		}
		if stuck[p.Change.Alert.No] {
			continue
		}
		f := w.facts(p.Change)
		if _, err := set.Script.run(ctx, x.Scripts, x.Loc, f, input(f, &p.Change.Alert)); err != nil {
			stuck[p.Change.Alert.No] = true
			if bad++; first == nil {
				first = err
			}
			continue
		}
		done[i], some = true, true
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	c.busy = false
	if ctx.Err() != nil && first != nil {
		return // logd stops, that is not the fault of the script
	}
	cut := c.gone - gone // some may have become too old meanwhile
	var rest []waiting
	for i := cut; i < len(list); i++ {
		if !done[i] {
			rest = append(rest, list[i])
		}
	}
	c.Wait = append(rest, c.Wait[max(0, len(list)-cut):]...)
	c.next = time.Now()
	if first != nil {
		c.next = c.next.Add(min(5*time.Minute, 15*time.Second<<c.try))
		c.try = min(c.try+1, 6)
	} else {
		c.try = 0
	}
	x.result(ByScript, c, first, some)
}
