package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"logd/internal/conf"
	"logd/internal/fault"
	"logd/internal/intake"
	"logd/internal/live"
	"logd/internal/notify"
	"logd/internal/state"
	"logd/internal/store"
	"logd/internal/watch"
	"logd/web"
)

const (
	lookEvery = 10 * time.Second // how often the engine compares everything with what is usual
	history   = 7 * 24 * time.Hour
)

// alerts connects the engine with the rest of the program and with the people.
type alerts struct {
	engine  *watch.Engine
	sender  *notify.Sender
	st      *state.Store
	tracker *fault.Tracker
	path    string
	saved   time.Time // the last time that all numbers of the errors were written
}

func newAlerts(c *conf.Config, st *state.Store, hub *live.Hub, in *intake.Server, w *store.Writer, k *store.Keeper, tracker *fault.Tracker, rate *atomic.Int64, started time.Time) *alerts {
	a := &alerts{st: st, tracker: tracker, path: filepath.Join(c.DataDir, "alerts.json"), saved: started}
	health := func() watch.Health {
		_, size, full, _ := w.Q.Stats()
		return watch.Health{Database: w.State().OK, Queue: int(size * 100 / max(1, c.QueueMax)), Full: full, Lost: in.Dropped.Load() + in.KernelDrops()}
	}
	disks := func(ctx context.Context) ([]watch.Disk, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var out []watch.Disk
		var x syscall.Statfs_t
		if err := syscall.Statfs(c.DataDir, &x); err == nil {
			out = append(out, watch.Disk{Name: "queue", Total: int64(x.Blocks) * int64(x.Bsize), Free: int64(x.Bavail) * int64(x.Bsize)})
		}
		if !w.Ready() {
			return nil, errors.New("the database is off")
		}
		list, err := k.Disks(ctx)
		for _, d := range list {
			name := "database"
			if d.Name != "default" {
				name = "archive"
			}
			out = slices.DeleteFunc(out, func(x watch.Disk) bool { return x.Name == "queue" && x.Total == d.Total }) // the same disk
			out = append(out, watch.Disk{Name: name, Total: d.Total, Free: d.Free})
		}
		return out, err
	}
	a.engine = watch.NewEngine(watch.World{
		Settings: func() watch.Settings { return st.Get().Watch },
		Watch:    func(host string) string { return st.Get().Hosts[host].Silent },
		Groups:   st.Grouped,
		Recent:   tracker.Recent,
		Sources:  hub.Known,
		Fresh:    tracker.Fresh,
		Get:      tracker.Get,
		Quiet:    tracker.Quiet,
		Since:    func() time.Time { return tracker.Since },
		Disks:    disks,
		Health:   health,
		History: func(ctx context.Context, now time.Time) ([]store.ErrorWindow, []store.SourceGaps, error) {
			if !w.Ready() {
				return nil, nil, nil
			}
			ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			from := now.Add(-history)
			errors, err := w.DB.ErrorWindows(ctx, from, tracker.Since, watch.QuietIn(st.Get().Exceptions, tracker.Groups, now.UnixMilli()))
			if err != nil {
				return nil, nil, err
			}
			gaps, err := w.DB.Gaps(ctx, from)
			return errors, gaps, err
		},
	}, started)

	a.sender = notify.New()
	a.sender.Settings = func() notify.Settings { return st.Get().Notify }
	a.sender.Words, a.sender.Loc, a.sender.Scripts = web.Words, c.Timezone, c.ScriptsDir
	a.sender.Name = func(ip string) string { return web.HostName(hub, st, ip) }
	a.sender.Moved = func(old, chat string) {
		err := st.Update(func(d *state.Data) error {
			for i, x := range d.Notify.Telegram.Chats {
				if x == old {
					d.Notify.Telegram.Chats[i] = chat
				}
			}
			return nil
		})
		log.Printf("alerts: the chat %s in Telegram has the new number %s %v", old, chat, err)
	}
	a.sender.Numbers = func() map[string]string {
		h, errors, free := health(), 0, 100.0
		for _, b := range tracker.Recent(time.Now()) {
			errors += b.N
		}
		_, size, _, _ := w.Q.Stats()
		if list, err := disks(context.Background()); err == nil {
			for _, d := range list {
				free = min(free, float64(d.Free)*100/float64(max(1, d.Total)))
			}
		}
		number := func(n int64) string { return strconv.FormatInt(n, 10) }
		return map[string]string{
			"logd.version": version, "logd.alerts": strconv.Itoa(a.engine.Open()), "logd.lines": number(rate.Load()), "logd.errors": strconv.Itoa(errors), "logd.queue": number(size),
			"logd.database": map[bool]string{true: "1", false: "0"}[h.Database], "logd.lost": number(h.Lost), "logd.disk.free": strconv.FormatFloat(free, 'f', 1, 64),
		}
	}
	a.load()
	return a
}

type alertsFile struct {
	Alerts json.RawMessage `json:"alerts"`
	Notify json.RawMessage `json:"notify"`
}

func (a *alerts) load() {
	b, err := os.ReadFile(a.path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var f alertsFile
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err == nil {
		err = a.engine.Load(f.Alerts)
	}
	if err == nil {
		err = a.sender.Load(f.Notify)
	}
	if err != nil {
		log.Printf("alerts: %s: %v; the list of alerts begins again", a.path, err)
	}
}

func (a *alerts) save() {
	x, err := a.engine.Dump(time.Now())
	y, e := a.sender.Dump()
	if err = errors.Join(err, e); err == nil {
		var b []byte
		if b, err = json.Marshal(alertsFile{x, y}); err == nil {
			err = state.WriteFile(a.path, b)
		}
	}
	if err != nil {
		log.Printf("alerts: %v", err)
	}
}

func saveFaults(t *fault.Tracker, path string) {
	b, err := t.Dump()
	if err == nil {
		err = state.WriteFile(path, b)
	}
	if err != nil {
		log.Printf("errors: %v", err)
	}
}

// run looks for alerts until ctx ends.
func (a *alerts) run(ctx context.Context, faults string) {
	sent := make(chan struct{})
	go func() { a.sender.Run(ctx); close(sent) }()
	defer func() { <-sent }()
	t := time.NewTicker(lookEvery)
	defer t.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			news := a.engine.Look(ctx, now)
			for _, c := range news {
				what := "alert"
				if c.Over {
					what = "alert is over"
				}
				log.Printf("%s: %s: %s", what, c.Alert.Who(a.sender.Name), c.Alert.Text)
			}
			a.sender.Send(news)
			if len(news) > 0 || n%6 == 0 {
				a.save()
			}
			if n%6 == 0 {
				a.tidy(now)
				if a.tracker.Changed() || now.Sub(a.saved) > time.Hour {
					a.saved = now
					saveFaults(a.tracker, faults)
				}
			}
		}
	}
}

// tidy removes exceptions whose time is over.
func (a *alerts) tidy(now time.Time) {
	over := func(x fault.Exception) bool { return x.Over(now.UnixMilli()) }
	if !slices.ContainsFunc(a.st.Get().Exceptions, over) {
		return
	}
	if err := a.st.Update(func(d *state.Data) error { d.Exceptions = slices.DeleteFunc(d.Exceptions, over); return nil }); err != nil {
		log.Printf("exceptions: %v", err)
	}
}
