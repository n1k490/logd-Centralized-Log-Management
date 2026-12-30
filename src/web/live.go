package web

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strconv"
	"time"

	"logd/internal/event"
	"logd/internal/filter"
	"logd/internal/live"
	"logd/internal/say"
)

const (
	firstScreen = 1000                  // events shown at once
	fewEvents   = 300                   // with fewer than this in memory the database is asked for older ones
	frame       = 50 * time.Millisecond // how often a browser gets new events
)

// live is the stream of one browser (server-sent events).
func (s *Server) live(w http.ResponseWriter, r *http.Request, u *session) error {
	q := r.URL.Query()
	f, err := s.filter(q)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // nginx in front must not collect the stream
	rc := http.NewResponseController(w)
	out := make([]byte, 0, 64<<10)
	last := uint64(0) // the newest event this browser has; it tells us after a broken connection
	// push sends one named message
	push := func(name string, data []byte) error {
		rc.SetWriteDeadline(time.Now().Add(20 * time.Second))
		out = append(append(append(out[:0], "event: "...), name...), '\n')
		if name == "log" {
			out = append(strconv.AppendUint(append(out, "id: "...), last, 10), '\n')
		}
		out = append(append(append(out, "data: "...), data...), "\n\n"...)
		if _, err := w.Write(out); err != nil {
			return err
		}
		return rc.Flush()
	}
	if err != nil {
		b, _ := json.Marshal(say.From(err))
		push("bad", b)
		return nil
	}

	only, screen := q.Get("sources") == "1", firstScreen
	last, _ = strconv.ParseUint(r.Header.Get("Last-Event-ID"), 10, 64)
	again := last > 0
	if again {
		screen *= 5
	}
	sub, first := s.Hub.Watch(f, screen, only)
	defer s.Hub.Leave(sub)
	if again { // only what came while the connection was broken
		first = slices.DeleteFunc(first, func(e *event.Event) bool { return e.ID <= last })
	}
	hello, _ := json.Marshal(map[string]string{"boot": s.Hub.Boot})
	if push("hello", hello) != nil || push("src", s.Hub.Sources()) != nil {
		return nil
	}
	body := make([]byte, 0, 64<<10)
	events := func(evs []*event.Event, dropped int) error {
		body = append(body[:0], `{"b":[`...)
		for i, e := range evs {
			if i > 0 {
				body = append(body, ',')
			}
			body = live.AppendEvent(body, e)
			last = max(last, e.ID)
		}
		body = append(strconv.AppendInt(append(body, `],"d":`...), int64(dropped), 10), '}')
		return push("log", body)
	}
	old := make(chan []byte, 1)
	if !only {
		if events(first, 0) != nil {
			return nil
		}
		if len(first) < fewEvents && !again { // the rest of the first screen comes from the database
			before := uint64(0)
			if len(first) > 0 {
				before = first[0].ID
			}
			go func() { old <- s.fetch(r.Context(), &f, before, 0, fewEvents) }()
		}
	}

	t := time.NewTicker(frame)
	defer t.Stop()
	check := time.Now()
	var buf []*event.Event
	for {
		select {
		case <-r.Context().Done():
			return nil
		case b := <-old:
			if len(b) > 2 && push("old", b) != nil {
				return nil
			}
		case b := <-sub.Ticks:
			if push("tick", b) != nil {
				return nil
			}
			if time.Since(check) > 15*time.Second { // the user may have been deleted meanwhile
				check = time.Now()
				if s.sessions.find(cookie(r)) == nil || !s.valid(u) {
					return nil
				}
			}
		case <-t.C:
			evs, dropped := sub.Take(buf)
			buf = evs
			if len(evs) > 0 && events(evs, dropped) != nil {
				return nil
			}
		}
	}
}

func cookie(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

// older returns events before a given one, for scrolling up.
func (s *Server) older(w http.ResponseWriter, r *http.Request, u *session) error {
	q := r.URL.Query()
	f, err := s.filter(q)
	if err != nil {
		return fail(say.From(err))
	}
	before, err := strconv.ParseUint(q.Get("before"), 10, 64)
	if err != nil {
		return fail(say.T("{0} must be a number", "before"))
	}
	ts, _ := strconv.ParseInt(q.Get("ts"), 10, 64)
	if err := s.database(); err != nil {
		return err
	}
	b := s.fetch(r.Context(), &f, before, ts, 500)
	if b == nil {
		return failure{http.StatusServiceUnavailable, say.T("The database did not answer in time")}
	}
	return sendJSON(w, b)
}

var databaseOff = failure{http.StatusServiceUnavailable, say.T("The database is off")}

// database tells why nothing can be read now.
func (s *Server) database() error {
	if s.Writer.Awake() {
		return nil
	}
	if x := s.Writer.State(); x.Alive { // it answers, but the tables are not ready
		return failure{http.StatusServiceUnavailable, x.Error}
	}
	return databaseOff
}

func sendJSON(w http.ResponseWriter, b []byte) error {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, err := w.Write(b)
	return err
}

// fetch reads up to n matching events with an id below before, as a JSON list, oldest first. nil means that the database did not answer.
func (s *Server) fetch(ctx context.Context, f *filter.Filter, before uint64, ts int64, n int) []byte {
	if !s.Writer.Ready() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if ts == 0 {
		ts = time.Now().UnixMilli()
	}
	if before == 0 {
		before = 1 << 62
	}
	rows, err := s.Writer.DB.Near(ctx, f, before, ts, false, n)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("web: older events: %v", err)
		}
		if rows == nil {
			return nil
		}
	}
	slices.Reverse(rows)
	return list(rows)
}

// list puts JSON values into one JSON list.
func list(rows [][]byte) []byte {
	return append(append([]byte{'['}, bytes.Join(rows, []byte{','})...), ']')
}
