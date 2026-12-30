package intake

import (
	"sync"
	"time"
)

const (
	drifts   = 2 * time.Minute  // a log that is this much later than usual was waiting somewhere
	settles  = 3 * time.Minute  // a difference that stays the same for so long comes from the clock of the server
	unusual  = 10 * time.Minute // the first log of a source may be this late
	zoneStep = 15 * time.Minute // time zones differ by multiples of this
	zoneMost = 14 * time.Hour
)

// drift tells old logs from new ones. After a break of the network a server sends everything that has waited, and a new server may
// begin with last week. Such logs say nothing about what is going on now. But the clock of a server may also be wrong, or a program
// writes the time of another zone; then every log is late by the same time.
type drift struct {
	mu    sync.Mutex
	known bool
	usual time.Duration // from the time in the log to its arrival
	last  time.Duration // the difference that may become the usual one
	since time.Time     // it is the same since then
}

func (d *drift) late(lag time.Duration, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.known && lag <= d.usual+drifts {
		d.usual, d.since = min(d.usual, lag), time.Time{}
		return false
	}
	if !d.known {
		off := (lag + time.Minute) % zoneStep // 0 to 2 minutes for a time zone
		if lag < unusual || lag < zoneMost && off < 2*time.Minute {
			d.known, d.usual = true, lag
			return false
		}
	}
	if d.since.IsZero() || (lag-d.last).Abs() > 10*time.Second {
		d.last, d.since = lag, now
	} else if now.Sub(d.since) > settles {
		d.known, d.usual, d.since = true, lag, time.Time{}
		return false
	}
	return true
}
