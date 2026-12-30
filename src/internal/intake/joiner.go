// Package intake receives syslog over TCP and UDP and turns lines into events.
package intake

import (
	"bytes"
	"time"

	"logd/internal/event"
	"logd/internal/format"
	"logd/internal/syslog"
)

const (
	quiet    = 150 * time.Millisecond // after this much silence an event is complete
	maxLines = 5000                   // lines of one event
	maxAhead = 10 * time.Minute       // a clock may be this much ahead
	maxOld   = 30 * 24 * time.Hour    // rsyslog may deliver after a long break
	maxNames = 20000
)

// joiner belongs to one sender. Lines of one application that belong together (a stack trace) become one event.
// Every application has its own open event, so lines of different applications never mix.
type joiner struct {
	s       *Server
	host    string
	sources map[string]*source
	names   map[string]string
	key     []byte
	open    []*source // every source with an open event, and some whose event is already finished
	fields  []byte
	out     []*event.Event
	lines   int
}

type source struct {
	app, hostname string
	stamped       bool // lines start with a time, so a line without one continues the event before it
	open          bool
	listed        bool // is in joiner.open
	ev            event.Event
	buf           []byte
	clean         int // bytes at the start of buf in which no secret has to be looked for
	n             int
	at            time.Time
	level         event.Level // of the last event, for a trace that arrives in two parts
	logger        string
	drift         *drift
}

func newJoiner(s *Server, host string) *joiner {
	return &joiner{s: s, host: host, sources: map[string]*source{}, names: map[string]string{}}
}

// name returns the same string for the same bytes, without a new allocation each time.
func (j *joiner) name(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if s, ok := j.names[string(b)]; ok {
		return s
	}
	if len(j.names) >= maxNames {
		clear(j.names)
	}
	s := string(bytes.ToValidUTF8(b, []byte("?")))
	j.names[string(b)] = s
	return s
}

func (j *joiner) source(h *syslog.Header) *source {
	j.key = append(append(append(j.key[:0], h.Hostname...), 0), h.App...)
	src := j.sources[string(j.key)]
	if src == nil {
		if len(j.sources) >= maxNames { // a sender that invents names; forget the finished ones
			for k, x := range j.sources {
				if !x.open {
					delete(j.sources, k)
				}
			}
		}
		src = &source{app: j.name(h.App), hostname: j.name(h.Hostname)}
		src.drift = j.s.driftOf(j.host, src.app)
		j.sources[string(j.key)] = src
	}
	return src
}

// add takes one syslog message.
func (j *joiner) add(m []byte, now time.Time) {
	j.lines += 1 + bytes.Count(bytes.TrimRight(m, "\r\n"), []byte{'\n'}) // Windows sends one text of many lines
	h, text := syslog.Parse(m)
	text = format.Plainer(text)
	fields := j.fieldsOf(&h)
	alone := len(fields) > 0 && len(bytes.TrimSpace(text)) == 0 // a device that writes everything there
	if alone {
		text, fields = fields, nil
	}
	src := j.source(&h)

	first := text
	if i := bytes.IndexByte(text, '\n'); i >= 0 {
		first = bytes.TrimRight(text[:i], "\r")
	}
	l := format.Parse(first, now, j.s.Loc)
	continues := l.Kind == format.Plain && !alone && (src.stamped || format.Trace(first))

	if continues && src.open && src.n < maxLines && len(src.buf)+len(text) < j.s.MaxEvent {
		src.buf = append(append(src.buf, '\n'), text...)
		src.n++
		src.at = now
		return
	}
	j.finish(src)
	if len(bytes.TrimSpace(text)) == 0 {
		return
	}

	recv := now.UnixMilli()
	e := event.Event{Recv: recv, Host: j.host, Hostname: src.hostname, App: src.app, Facility: h.Facility}
	switch {
	case sane(l.TS, now):
		e.TS = l.TS
	case sane(h.Time, now):
		e.TS = h.Time
	default:
		e.TS = recv
	}
	e.Late = src.drift.late(time.Duration(recv-e.TS)*time.Millisecond, now)
	e.Level = event.FromSeverity(h.Severity)
	if l.HasLevel {
		e.Level = l.Level
	} else if continues && src.level > e.Level {
		e.Level, e.Logger = src.level, src.logger
	} else if format.Trace(first) {
		e.Level = event.Error
	}
	if len(l.Logger) > 0 {
		e.Logger = j.name(l.Logger)
	} else if len(h.ID) > 0 && len(h.ID) <= 64 {
		e.Logger = j.name(h.ID)
	} else if n := syslog.Param(h.Data, "EventID"); len(n) > 0 && len(n) <= 10 { // Windows
		e.Logger = j.name(append([]byte("EventID "), n...))
	}
	if e.App == "" {
		if e.App = j.s.AppOf(j.host); e.App == "" {
			e.App = j.name(l.App)
		}
	}
	e.Body = uint16(min(65535, format.Units(first[:l.Body])))
	if l.Kind == format.App && l.Body < 4096 {
		e.Head = uint16(l.Body)
	}
	src.buf, src.clean = src.buf[:0], int(e.Head)
	if len(fields) > 0 { // they are searched and kept, but people see the text first
		if j.s.Mask {
			if m := format.Mask(fields); m != nil {
				fields = m
			}
		}
		src.buf = append(append(src.buf, fields...), ' ')
		src.clean, e.Head = len(src.buf)+src.clean, 0
		if n := format.Units(src.buf) + int(e.Body); n < 65535 {
			e.Body = uint16(n)
		} else {
			e.Body = 0
		}
	}
	src.ev, src.open, src.n, src.at = e, true, 1, now
	if !src.listed {
		src.listed = true
		j.open = append(j.open, src)
	}
	src.buf = append(src.buf, text...)
	src.buf = src.buf[:min(len(src.buf), j.s.MaxEvent)]
	src.clean = min(src.clean, len(src.buf))
	switch l.Kind {
	case format.App:
		src.stamped = true
		src.level, src.logger = e.Level, e.Logger
	case format.Access, format.Device: // never more than one line
		src.stamped = false
		j.finish(src)
	}
}

// fieldsOf returns what the header says about the message itself: RT_FLOW_SESSION_DENY [junos@2636.1.1.1.2.39 source-address="10.0.0.1"]
func (j *joiner) fieldsOf(h *syslog.Header) []byte {
	if len(h.ID) == 0 && len(h.Data) == 0 {
		return nil
	}
	j.fields = append(j.fields[:0], h.ID...)
	if len(h.ID) > 0 && len(h.Data) > 0 {
		j.fields = append(j.fields, ' ')
	}
	j.fields = append(j.fields, h.Data...)
	return format.Plainer(j.fields)
}

func sane(ms int64, now time.Time) bool {
	d := now.UnixMilli() - ms
	return ms > 0 && d > -maxAhead.Milliseconds() && d < maxOld.Milliseconds()
}

func (j *joiner) finish(src *source) {
	if !src.open {
		return
	}
	src.open = false
	e := src.ev
	e.Msg = string(src.buf)
	if j.s.Mask { // the head has only time, level and names; a class called AccessToken is not a secret
		if m := format.Mask(src.buf[src.clean:]); m != nil {
			e.Msg = e.Msg[:src.clean] + string(m)
		}
	}
	n, _, _, _ := event.Clock(e.Msg[:e.Head], e.TS)
	e.Clock = uint8(n)
	if cap(src.buf) > 64<<10 { // do not keep the memory of one giant event
		src.buf = nil
	}
	j.out = append(j.out, &e)
}

// expire completes the events that got no new line for a while. It reports whether some are still open.
func (j *joiner) expire(now time.Time) (open bool) {
	left := j.open[:0]
	for _, src := range j.open {
		if src.open && now.Sub(src.at) >= quiet {
			j.finish(src)
		}
		if src.open {
			left = append(left, src)
		} else {
			src.listed = false
		}
	}
	clear(j.open[len(left):])
	j.open = left
	return len(left) > 0
}

func (j *joiner) finishAll() {
	for _, src := range j.open {
		j.finish(src)
		src.listed = false
	}
	j.open = nil
}
