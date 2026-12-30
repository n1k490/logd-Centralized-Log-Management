// Package event holds the one type that travels through the whole program: a log event.
package event

import (
	"strings"
	"sync/atomic"
	"time"
)

type Level uint8

const (
	Trace Level = iota
	Debug
	Info
	Warn
	Error
	Fatal
)

var LevelNames = [...]string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR", "FATAL"}

func (l Level) String() string { return LevelNames[l] }

// Event is one record: usually one line, or a line with the stack trace that follows it.
type Event struct {
	ID       uint64 // grows all the time, also over restarts
	Recv     int64  // unix ms, when logd received it
	TS       int64  // unix ms, the time written in the line, or Recv if there is none
	Host     string // IP address of the sender
	Hostname string // name in the syslog header
	App      string // application: the syslog tag
	Facility uint8
	Level    Level
	Logger   string // class or component, if the line names one
	Body     uint16 // where the text starts in Msg after time, level and logger; counted as JavaScript counts
	Head     uint16 // the same place in bytes, 0 if the line has no such beginning
	Clock    uint8  // bytes of the time at the start of Msg, if it is the time in TS
	Late     bool   // came long after it was written, for example because the network was off
	Fault    uint64 // which error it is, see package fault; 0: none
	Msg      string // the text exactly as it was sent
}

// IDs are milliseconds since 2025 times 4096, so that they stay exact in JavaScript.
const idEpoch = 1735689600000

var lastID atomic.Uint64

// NextIDs reserves n numbers and returns the first one.
func NextIDs(n int) uint64 {
	now := uint64(time.Now().UnixMilli()-idEpoch) << 12
	for {
		last := lastID.Load()
		first := max(last+1, now)
		if lastID.CompareAndSwap(last, first+uint64(n)-1) {
			return first
		}
	}
}

// ParseLevel understands the usual level names in any case.
func ParseLevel(s string) (Level, bool) {
	switch strings.ToUpper(s) {
	case "TRACE", "FINEST", "FINER", "ALL":
		return Trace, true
	case "DEBUG", "FINE", "DBG":
		return Debug, true
	case "INFO", "INFORMATION", "INFORMATIONAL", "NOTICE", "CONFIG", "LOG", "STDOUT":
		return Info, true
	case "WARN", "WARNING":
		return Warn, true
	case "ERROR", "ERR", "SEVERE", "STDERR":
		return Error, true
	case "FATAL", "CRITICAL", "CRIT", "ALERT", "EMERG", "EMERGENCY", "PANIC":
		return Fatal, true
	}
	return Info, false
}

// FromSeverity turns a syslog severity (0 emergency ... 7 debug) into a level.
func FromSeverity(s uint8) Level {
	switch {
	case s <= 2:
		return Fatal
	case s == 3:
		return Error
	case s == 4:
		return Warn
	case s <= 6:
		return Info
	}
	return Debug
}
