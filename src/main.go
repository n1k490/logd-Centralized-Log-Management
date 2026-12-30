// logd is a central log server: it receives syslog, shows it live in the browser and keeps it in ClickHouse.
//
//	logd [-config file]                    run
//	logd [-config file] check              test the configuration and the database
//	logd [-config file] passwd NAME [ROLE] create a user or change the password; ROLE: admin, editor, viewer
//	logd version
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata" // time zones also on systems without the tzdata package

	"logd/internal/conf"
	"logd/internal/event"
	"logd/internal/fault"
	"logd/internal/intake"
	"logd/internal/live"
	"logd/internal/queue"
	"logd/internal/state"
	"logd/internal/store"
	"logd/internal/watch"
	"logd/web"
)

var version = "0.5.0"

func main() {
	log.SetFlags(0) // journald adds the time
	path := flag.String("config", "/etc/logd/logd.conf", "configuration file")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, "logd [-config FILE]                      run the server\nlogd [-config FILE] check                test the configuration and the database\nlogd [-config FILE] passwd NAME [ROLE]   create a user or change the password; ROLE: admin, editor, viewer\nlogd version\n")
	}
	flag.Parse()
	var err error
	switch cmd := flag.Arg(0); cmd {
	case "version":
		fmt.Println("logd", version)
	case "", "check", "passwd":
		var c *conf.Config
		if c, err = conf.Load(*path); err != nil {
			break
		}
		switch cmd {
		case "check":
			err = check(c)
		case "passwd":
			err = passwd(c, flag.Arg(1), flag.Arg(2))
		default:
			err = run(c)
		}
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "logd:", err)
		os.Exit(1)
	}
}

func database(c *conf.Config) *store.DB {
	return store.NewDB(c.ClickHouse, c.ClickHouseUser, c.ClickHousePass, c.Database, c.ArchiveStorage)
}

func check(c *conf.Config) error {
	fmt.Println("configuration: ok")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := database(c)
	v, err := db.Version(ctx)
	if err != nil {
		return fmt.Errorf("ClickHouse: %w", err)
	}
	if err := db.Check(ctx); err != nil {
		return fmt.Errorf("ClickHouse %s: %w", v, err)
	}
	fmt.Printf("ClickHouse %s: ok\n", v)
	return nil
}

func run(c *conf.Config) error {
	started := time.Now()
	st, err := state.Open(c.DataDir)
	if err != nil {
		return err
	}
	q, err := queue.Open(filepath.Join(c.DataDir, "queue"), c.QueueMax)
	if err != nil {
		return err
	}
	reserve := float64(c.DiskMinFree) / 100 / 5 // the guard starts at disk_min_free, a fifth of it is never touched
	q.Reserve = reserve
	if n, size, _, _ := q.Stats(); n > 0 {
		log.Printf("queue: %d files (%d MB) from the last run will be stored now", n, size>>20)
	}
	hub := live.New()
	known := filepath.Join(c.DataDir, "sources.json")
	if b, err := os.ReadFile(known); err == nil {
		var list []live.Known
		if json.Unmarshal(b, &list) == nil {
			hub.Restore(list)
		}
	}

	tracker := fault.NewTracker()
	faults := filepath.Join(c.DataDir, "faults.json")
	if err := tracker.Load(faults); err != nil {
		log.Printf("errors: %v; all errors count as new", err)
	}
	tracker.SetExceptions(st.Get().Exceptions)

	placer := &store.Placer{Loc: c.Timezone}
	db := database(c)
	db.Reserve = reserve
	writer := &store.Writer{DB: db, Q: q, Place: placer.Place}
	keeper := &store.Keeper{W: writer, Rules: func() []store.Rule { return st.Get().Rules }, Loc: c.Timezone, MinFree: c.DiskMinFree}
	writer.Look = keeper.Wake
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	placer.SetRules(st.Get().Rules)
	var alerts *alerts
	in := &intake.Server{Loc: c.Timezone, MaxEvent: c.MaxEvent, Mask: c.MaskSecrets,
		AppOf: func(host string) string { return st.Get().Hosts[host].App },
		Sink: func(evs []*event.Event, wait bool) bool {
			id := event.NextIDs(len(evs))
			for i, e := range evs {
				e.ID = id + uint64(i)
			}
			tracker.Take(evs)
			hub.Publish(evs)
			alerts.engine.Take(evs)
			return writer.Take(evs, wait)
		}}
	var rate atomic.Int64
	alerts = newAlerts(c, st, hub, in, writer, keeper, tracker, &rate, started)
	st.OnChange = func(d *state.Data) {
		placer.SetRules(d.Rules)
		tracker.SetExceptions(d.Exceptions)
		alerts.engine.Again()
	}

	site := &web.Server{Hub: hub, State: st, Intake: in, Writer: writer, Keeper: keeper, Faults: tracker, Alerts: alerts.engine, Notify: alerts.sender, Loc: c.Timezone, Version: version, Rate: rate.Load, Started: started, Secure: c.WebTLS != "off"}
	handler, err := site.Handler(c.DataDir)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10, ErrorLog: log.New(quiet{}, "", 0)}
	l, err := net.Listen("tcp", c.Web)
	if err != nil {
		return fmt.Errorf("web: %w", err)
	}
	if srv.TLSConfig, err = web.TLS(c.WebTLS, c.WebCert, c.WebKey, c.DataDir); err != nil {
		return err
	}

	keeper.Start(ctx)
	writer.Start()
	if err := in.Start(c.ListenTCP, c.ListenUDP); err != nil {
		writer.Close()
		return err
	}
	bad := make(chan error, 1)
	go func() {
		var err error
		if srv.TLSConfig != nil {
			err = srv.ServeTLS(l, "", "")
		} else {
			err = srv.Serve(l)
		}
		if !errors.Is(err, http.ErrServerClosed) {
			bad <- fmt.Errorf("web: %w", err)
		}
	}()
	go every(ctx, hub, in, writer, st, alerts.engine, known, &rate)
	done := make(chan struct{})
	go func() { alerts.run(ctx, faults); close(done) }()

	scheme := map[bool]string{true: "https", false: "http"}[srv.TLSConfig != nil]
	log.Printf("logd %s: syslog on tcp %s, udp %s; web on %s://%s", version, or(c.ListenTCP, "off"), or(c.ListenUDP, "off"), scheme, l.Addr())
	if len(st.Get().Users) == 0 {
		log.Printf("nobody can log in yet, create the first user with: logd passwd NAME admin")
	}
	systemd("READY=1")

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	select {
	case s := <-sig:
		log.Printf("stopping (%v)", s)
	case err = <-bad:
	}
	systemd("STOPPING=1")
	cancel()
	in.Stop() // first finish what has arrived, then write it down
	writer.Close()
	<-done
	saveKnown(hub, known)
	alerts.save()
	saveFaults(tracker, faults)
	srv.Close()
	n, size, _, _ := q.Stats()
	log.Printf("stopped; %d files (%d KB) wait on disk for the next start", n, size>>10)
	return err
}

// every does the small regular jobs.
func every(ctx context.Context, hub *live.Hub, in *intake.Server, w *store.Writer, st *state.Store, engine *watch.Engine, known string, rate *atomic.Int64) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last, lastErr := int64(0), ""
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			lines := in.Lines.Load()
			rate.Store(lines - last)
			last = lines
			hub.Tick(now, fmt.Sprintf(`"r":%d,"db":%t,"a":%d,"look":"%s"`, rate.Load(), w.State().OK, engine.Open(), st.Look()))
			if n%2 == 0 { // the command line may have changed a password
				text := ""
				if err := st.Refresh(); err != nil {
					text = err.Error()
				}
				if text != lastErr && text != "" {
					log.Print(text)
				}
				lastErr = text
			}
			if n%60 == 0 {
				hub.Forget(now.Add(-30 * 24 * time.Hour).UnixMilli())
				saveKnown(hub, known)
			}
		}
	}
}

func saveKnown(hub *live.Hub, path string) {
	b, err := json.Marshal(hub.Known())
	if err == nil {
		err = state.WriteFile(path, b)
	}
	if err != nil {
		log.Printf("sources: %v", err)
	}
}

// quiet drops the messages about browsers that do not trust the certificate yet.
type quiet struct{}

func (quiet) Write(b []byte) (int, error) {
	if s := string(b); !strings.Contains(s, "TLS handshake error") {
		log.Print(strings.TrimSpace(s))
	}
	return len(b), nil
}

func or(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

// systemd tells systemd about the state of the service.
func systemd(s string) {
	if a := os.Getenv("NOTIFY_SOCKET"); a != "" {
		if c, err := net.Dial("unixgram", a); err == nil {
			c.Write([]byte(s))
			c.Close()
		}
	}
}

func passwd(c *conf.Config, name, role string) error {
	if name == "" {
		return fmt.Errorf("usage: logd passwd NAME [admin|editor|viewer]")
	}
	st, err := state.Open(c.DataDir)
	if err != nil {
		return err
	}
	if st.Get().User(name) == nil && role == "" {
		return fmt.Errorf("%s is new, say what the user may do: logd passwd %s admin|editor|viewer", name, name)
	}
	in := bufio.NewReader(os.Stdin)
	ask := func(text string) (string, error) {
		back := hide()
		defer back()
		fmt.Fprint(os.Stderr, text)
		s, err := in.ReadString('\n')
		if back != nil {
			fmt.Fprintln(os.Stderr)
		}
		if s == "" && err != nil {
			return "", err
		}
		return strings.TrimRight(s, "\r\n"), nil
	}
	p, err := ask(fmt.Sprintf("Password for %s (at least %d characters): ", name, state.MinPassword))
	if err != nil {
		return err
	}
	if terminal() {
		p2, err := ask("Again: ")
		if err != nil {
			return err
		}
		if p != p2 {
			return fmt.Errorf("the passwords are different, nothing was changed")
		}
	}
	if err := st.Update(func(d *state.Data) error { return d.SetPassword(name, role, p) }); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "saved")
	return nil
}
