package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"logd/internal/say"
	"logd/internal/watch"
)

const (
	pause   = 30 * time.Second // between two messages, what happens meanwhile comes together
	keep    = 24 * time.Hour   // a message that could not be sent for so long is no news any more
	most    = 500              // changes that wait for one channel
	inOne   = 10               // changes in one message
	metrics = time.Minute      // how often Zabbix gets the numbers
)

// Names of the channels.
const (
	ByMail     = "mail"
	ByTelegram = "telegram"
	ByZabbix   = "zabbix"
	ByScript   = "script"
)

// Sender sends the news. If a channel does not work, they wait and are sent later.
type Sender struct {
	Settings func() Settings
	Words    func(lang string) say.Words
	Name     func(ip string) string // of a server
	Loc      *time.Location
	Numbers  func() map[string]string // for the items of Zabbix
	Moved    func(old, new string)    // a chat in Telegram has a new number
	Scripts  string                   // the directory of the scripts

	mu       sync.Mutex
	channels map[string]*channel
	wake     chan struct{}
	numbers  time.Time
}

type channel struct {
	Wait []waiting      `json:"wait"`
	Done map[string]int `json:"done,omitempty"` // some recipients have already got the first so many of them
	OK   int64          `json:"ok"`             // unix ms of the last message
	Bad  int64          `json:"bad"`            // since then there is a problem, 0: everything is good
	Some bool           `json:"some,omitempty"` // the problem concerns only some of the recipients
	Err  *say.Text      `json:"error,omitempty"`

	next time.Time
	try  int
	busy bool
	gone int // so many have left Wait since the start
}

// drop takes the first n out of the queue.
func (c *channel) drop(n int) {
	c.Wait, c.gone = c.Wait[n:], c.gone+n
	for who, k := range c.Done {
		if c.Done[who] = k - n; k <= n {
			delete(c.Done, who)
		}
	}
}

type waiting struct {
	At     int64        `json:"at"`
	Change watch.Change `json:"change"`
}

func New() *Sender {
	return &Sender{channels: map[string]*channel{ByMail: {}, ByTelegram: {}, ByZabbix: {}, ByScript: {}}, wake: make(chan struct{}, 1)}
}

// final is an error of one recipient that will not go away if the message is sent again: the address or the chat does not exist.
type final struct{ error }

func (f final) Unwrap() error { return f.error }

// to lists who gets the messages of a channel.
func (s *Settings) to(name string) []string {
	switch name {
	case ByMail:
		return s.Mail.To
	case ByTelegram:
		return s.Telegram.Chats
	}
	return []string{s.Zabbix.Server}
}

func (s *Settings) on(name string) bool {
	switch name {
	case ByMail:
		return s.Mail.On
	case ByTelegram:
		return s.Telegram.On
	case ByScript:
		return s.Script.On
	}
	return s.Zabbix.On
}

// Send puts news into the queues of all channels that are switched on.
func (x *Sender) Send(news []watch.Change) {
	if len(news) == 0 {
		return
	}
	set := x.Settings()
	x.mu.Lock()
	for name, c := range x.channels {
		if !set.on(name) {
			continue
		}
		for _, n := range news {
			if n.Quiet && (name == ByMail || name == ByTelegram) { // in the other places every alert has to be closed
				continue
			}
			c.Wait = append(c.Wait, waiting{time.Now().UnixMilli(), n})
		}
		if n := len(c.Wait) - most; n > 0 {
			c.drop(n)
		}
	}
	x.mu.Unlock()
	select {
	case x.wake <- struct{}{}:
	default:
	}
}

// Run sends everything until ctx ends.
func (x *Sender) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-x.wake:
		}
		now := time.Now()
		set := x.Settings()
		x.mu.Lock()
		for name, c := range x.channels {
			if !set.on(name) {
				c.drop(len(c.Wait))
				c.Bad, c.Some, c.Err, c.try = 0, false, nil, 0
				continue
			}
			for len(c.Wait) > 0 && now.UnixMilli()-c.Wait[0].At > keep.Milliseconds() {
				c.drop(1)
			}
			if !c.busy && len(c.Wait) > 0 && !now.Before(c.next) {
				c.busy = true
				if name == ByScript {
					go x.scripts(ctx, c, set)
				} else {
					go x.work(ctx, name, c, set)
				}
			}
		}
		if set.Zabbix.On && now.Sub(x.numbers) >= metrics && !x.channels[ByZabbix].busy {
			x.numbers = now
			x.channels[ByZabbix].busy = true
			go x.sendNumbers(ctx, set)
		}
		x.mu.Unlock()
	}
}

func (x *Sender) work(ctx context.Context, name string, c *channel, set Settings) {
	x.mu.Lock()
	list := slices.Clone(c.Wait)
	n, gone := len(list), c.gone
	to := set.to(name)
	parts := map[int][]string{} // who still needs what
	for _, who := range to {
		if k := c.Done[who]; k < n {
			parts[k] = append(parts[k], who)
		}
	}
	x.mu.Unlock()
	failed := map[string]error{}
	for _, k := range slices.Sorted(maps.Keys(parts)) {
		maps.Copy(failed, x.deliver(ctx, name, set, list[k:], parts[k]))
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	c.busy = false
	n = max(0, n-(c.gone-gone)) // some may have become too old meanwhile
	some := len(failed) < len(to)
	var first error
	waits := false
	if c.Done == nil {
		c.Done = map[string]int{}
	}
	for _, who := range to {
		err := failed[who]
		if first == nil {
			first = err
		}
		var f final
		if err == nil || some && errors.As(err, &f) { // the others have it, so nobody waits for a wrong address
			c.Done[who] = n
		} else {
			waits = true
		}
	}
	if waits {
		c.next = time.Now().Add(min(5*time.Minute, 15*time.Second<<c.try))
		c.try = min(c.try+1, 6)
		var l later
		if errors.As(first, &l) {
			c.next = time.Now().Add(l.after + time.Second)
		}
	} else {
		c.drop(n)
		c.Done = nil
		c.next, c.try = time.Now().Add(pause), 0
	}
	x.result(name, c, first, some)
}

// result remembers how it went. some: at least one recipient has got the message.
func (x *Sender) result(name string, c *channel, err error, some bool) {
	now := time.Now().UnixMilli()
	if err == nil {
		if c.Bad != 0 {
			log.Printf("alerts: %s works again", name)
		}
		c.OK, c.Bad, c.Some, c.Err = now, 0, false, nil
		return
	}
	t := say.From(err)
	if c.Err == nil || c.Err.String() != t.String() {
		log.Printf("alerts: %s by %s: %v", map[bool]string{true: "not everybody gets the messages", false: "nothing can be sent"}[some], name, err)
	}
	if c.Some = some; some {
		c.OK = now
	}
	if c.Err = &t; c.Bad == 0 {
		c.Bad = now
	}
}

// Again forgets the problems, because somebody has changed the settings. What waits is sent at once.
func (x *Sender) Again() {
	x.mu.Lock()
	for _, c := range x.channels {
		c.Bad, c.Some, c.Err, c.try, c.next = 0, false, nil, 0, time.Time{}
	}
	x.mu.Unlock()
}

func (x *Sender) sendNumbers(ctx context.Context, set Settings) {
	var l []value
	now := time.Now().Unix()
	for k, v := range x.Numbers() {
		l = append(l, value{Host: set.Zabbix.Host, Key: k, Value: v, Clock: now})
	}
	err := set.Zabbix.send(ctx, l)
	x.mu.Lock()
	defer x.mu.Unlock()
	c := x.channels[ByZabbix]
	c.busy = false
	x.result(ByZabbix, c, err, false)
}

func forAll(to []string, err error) map[string]error {
	out := map[string]error{}
	for _, who := range to {
		if err != nil {
			out[who] = err
		}
	}
	return out
}

// deliver sends one message about all changes. It returns the errors of those who have not got it.
func (x *Sender) deliver(ctx context.Context, name string, set Settings, waits []waiting, to []string) map[string]error {
	list := make([]watch.Change, len(waits))
	for i, w := range waits {
		list[i] = w.Change
	}
	w := writer{words: x.Words(set.Lang), name: x.Name, loc: x.Loc, base: set.Base}
	switch name {
	case ByMail:
		return set.Mail.send(ctx, w.subject(list), w.plain(list), to)
	case ByTelegram:
		return x.telegram(ctx, set.Telegram, w.html(list), to)
	}
	var l []value
	for i, c := range list {
		// Zabbix looks at the newest value of that moment, so every event needs a time of its own
		at := time.UnixMilli(waits[i].At).Add(time.Duration(i))
		l = append(l, value{set.Zabbix.Host, "logd.event", w.event(c), at.Unix(), at.Nanosecond()})
	}
	return forAll(to, set.Zabbix.send(ctx, l))
}

func (x *Sender) telegram(ctx context.Context, t Telegram, text string, to []string) map[string]error {
	failed := map[string]error{}
	for _, c := range to {
		moved, err := t.send(ctx, c, text)
		if err != nil {
			failed[c] = err
			var f final
			if errors.As(err, &f) && len(t.Chats) > 1 {
				failed[c] = final{say.T("Chat {0}: {1}", c, say.From(f.error))}
			}
		} else if moved != "" && x.Moved != nil {
			x.Moved(c, moved)
		}
	}
	return failed
}

// Test sends a message now and tells what has happened. output is what a script has written.
func (x *Sender) Test(ctx context.Context, name string, set Settings) (output string, err error) {
	w := x.Words(set.Lang)
	hello, text := say.T("This is a test from logd").In(w), say.T("If you can read this, alerts will come here.").In(w)
	if name == ByScript {
		f := map[string]string{"subject": "[logd] " + hello, "message": text, "state": "test", "level": "warning", "number": "0", "kind": "test", "server": "server-1", "ip": "10.0.0.1", "app": "app",
			"error": "Payment … failed", "time": time.Now().In(x.Loc).Format("2006-01-02 15:04:05"), "url": strings.TrimRight(set.Base, "/")}
		return set.Script.run(ctx, x.Scripts, x.Loc, f, input(f, nil))
	}
	return "", x.test(ctx, name, set, hello, text)
}

func (x *Sender) test(ctx context.Context, name string, set Settings, hello, text string) error {
	var failed map[string]error
	switch name {
	case ByMail:
		failed = set.Mail.send(ctx, "[logd] "+hello, text+"\n\n"+set.Base+"\n", set.Mail.To)
	case ByTelegram:
		failed = x.telegram(ctx, set.Telegram, "<b>"+html.EscapeString(hello)+"</b>\n"+html.EscapeString(text), set.Telegram.Chats)
	default:
		return set.Zabbix.send(ctx, []value{{Host: set.Zabbix.Host, Key: "logd.version", Value: x.Numbers()["logd.version"], Clock: time.Now().Unix()}})
	}
	for _, who := range set.to(name) {
		if err := failed[who]; err != nil {
			return err
		}
	}
	return nil
}

// Status is the state of one channel for the settings page.
type Status struct {
	Waiting int       `json:"waiting"`
	OK      int64     `json:"ok"`
	Bad     int64     `json:"bad"`
	Some    bool      `json:"some"` // others get the messages
	Error   *say.Text `json:"error"`
}

func (x *Sender) Status() map[string]Status {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := map[string]Status{}
	for name, c := range x.channels {
		out[name] = Status{len(c.Wait), c.OK, c.Bad, c.Some, c.Err}
	}
	return out
}

// Dump returns what still has to be sent, for the next start.
func (x *Sender) Dump() ([]byte, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return json.Marshal(x.channels)
}

func (x *Sender) Load(b []byte) error {
	var m map[string]*channel
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for name, c := range m {
		if x.channels[name] != nil && c != nil {
			x.channels[name] = c
		}
	}
	return nil
}

/* ---------- texts ---------- */

type writer struct {
	words say.Words
	name  func(string) string
	loc   *time.Location
	base  string
}

func (w writer) say(f string, a ...any) string { return say.Text{F: f, A: a}.In(w.words) }

// long writes how long something took.
func long(ms int64) say.Text {
	switch m := ms / 60000; {
	case m < 120:
		return say.T("{0} min", max(1, m))
	case m < 48*60:
		return say.T("{0} h", m/60)
	default:
		return say.T("{0} d", m/60/24)
	}
}

// lines describes a change: who it is about, what has happened, and more if there is more to say.
func (w writer) lines(c watch.Change) (who, what string, more []string) {
	a := &c.Alert
	who = a.Who(w.name).In(w.words)
	if c.Over && c.Quiet && a.Kind != watch.Texts {
		return who, say.T("It is closed after {0}", long(a.End-a.Start)).In(w.words), nil
	} else if c.Over {
		return who, over(a).In(w.words), nil
	}
	what = a.Text.In(w.words)
	if a.Title != "" {
		t := oneLine(a.Title, 400)
		switch a.Kind {
		case watch.Errors:
			t = say.T("Most often: {0}", t).In(w.words)
		case watch.Texts:
			t = say.T("The last one: {0}", t).In(w.words)
		}
		more = append(more, t)
	}
	if len(a.Hosts) > 0 {
		var l []string
		for i, h := range a.Hosts {
			if i == 12 {
				l = append(l, say.T("{0} more", len(a.Hosts)-i).In(w.words))
				break
			}
			l = append(l, w.name(h))
		}
		more = append(more, say.T("Servers: {0}", strings.Join(l, ", ")).In(w.words))
	}
	if a.Kind == watch.Texts && a.Host != "" {
		more = append(more, a.App+", "+w.name(a.Host))
	}
	return who, what, append(more, say.T("Since {0}", time.UnixMilli(a.Start).In(w.loc).Format("2006-01-02 15:04")).In(w.words))
}

func over(a *watch.Alert) say.Text {
	took := long(a.End - a.Start)
	switch {
	case a.Stays:
		return say.T("It goes on like this for 24 hours, so from now on it counts as usual")
	case a.Kind == watch.Errors:
		return say.T("It is over after {0}: {1} errors, at most {2} in 5 minutes", took, a.N, a.Peak)
	case a.Kind == watch.Silent:
		return say.T("Logs come again, there were none for {0}", took)
	case a.Kind == watch.Disks:
		return say.T("There is enough free space again")
	case a.About == "database":
		return say.T("The database works again, it was off for {0}", took)
	case a.About == "queue":
		return say.T("The queue on disk is nearly empty again")
	case a.About == "lost":
		return say.T("No more logs are lost. {0} were lost in total.", a.N)
	}
	return say.T("It is over after {0}", took)
}

func (w writer) link(a *watch.Alert) string {
	if w.base == "" {
		return ""
	}
	return strings.TrimRight(w.base, "/") + "/#/alerts?no=" + strconv.FormatInt(a.No, 10)
}

func (w writer) subject(list []watch.Change) string {
	if len(list) == 1 {
		who, what, _ := w.lines(list[0])
		if list[0].Over {
			return "[logd] " + say.T("Over: {0}", who).In(w.words)
		}
		return "[logd] " + who + ": " + oneLine(what, 120)
	}
	var began, ended []string
	for _, c := range list {
		if who, _, _ := w.lines(c); c.Over {
			ended = append(ended, who)
		} else {
			began = append(began, who)
		}
	}
	names := func(l []string) string { return strings.Join(l[:min(3, len(l))], "; ") }
	switch {
	case len(ended) == 0:
		return "[logd] " + say.T("{0} alerts: {1}", len(began), names(began)).In(w.words)
	case len(began) == 0:
		return "[logd] " + say.T("{0} alerts are over: {1}", len(ended), names(ended)).In(w.words)
	}
	return "[logd] " + say.T("New: {0}, over: {1}. {2}", len(began), len(ended), names(began)).In(w.words)
}

func (w writer) plain(list []watch.Change) string {
	var b strings.Builder
	for i, c := range list {
		if i == 5*inOne {
			b.WriteString(say.T("{0} more", len(list)-i).In(w.words) + "\n")
			break
		}
		who, what, more := w.lines(c)
		b.WriteString(who + "\n" + what + "\n")
		for _, m := range more {
			b.WriteString(m + "\n")
		}
		if l := w.link(&c.Alert); l != "" {
			b.WriteString(l + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (w writer) html(list []watch.Change) string {
	var b strings.Builder
	for i, c := range list {
		who, what, more := w.lines(c)
		sign := "🟠"
		if c.Over {
			sign = "🟢"
		} else if c.Alert.High() {
			sign = "🔴"
		}
		s := sign + " <b>" + html.EscapeString(oneLine(who, 200)) + "</b>\n" + html.EscapeString(what) + "\n"
		for _, m := range more {
			s += html.EscapeString(m) + "\n"
		}
		if l := w.link(&c.Alert); l != "" && !c.Over {
			s += `<a href="` + html.EscapeString(l) + `">` + html.EscapeString(say.T("Open").In(w.words)) + "</a>\n"
		}
		if i == inOne || b.Len()+len(s) > longest-100 {
			b.WriteString(say.T("{0} more", len(list)-i).In(w.words))
			break
		}
		b.WriteString(s + "\n")
	}
	return b.String()
}

// event writes a change for the trigger in Zabbix: PROBLEM|12|high|text or OK|12|high|text
func (w writer) event(c watch.Change) string {
	who, what, more := w.lines(c)
	state, level := "PROBLEM", "warning"
	if c.Over {
		state = "OK"
	}
	if c.Alert.High() {
		level = "high"
	}
	s := who + ": " + what
	if len(more) > 1 { // without the time, Zabbix shows it anyway
		s = strings.TrimSuffix(s, ".") + ". " + strings.Join(more[:len(more)-1], ". ")
	}
	return fmt.Sprintf("%s|%d|%s|%s", state, c.Alert.No, level, oneLine(s, 1500))
}
