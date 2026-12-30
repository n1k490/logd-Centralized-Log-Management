package store

import (
	"testing"
	"time"
)

// The steps must find a good size by themselves, whatever a question costs.
func TestPace(t *testing.T) {
	for _, c := range []struct {
		name        string
		fixed       time.Duration
		perMillion  time.Duration
		least, most time.Duration // of a step after the first ones
	}{
		{"a word in the index", 10 * time.Millisecond, 8 * time.Millisecond, 300 * time.Millisecond, 500 * time.Millisecond},
		{"reading the text on a small server", 5 * time.Millisecond, 900 * time.Millisecond, 300 * time.Millisecond, 500 * time.Millisecond},
		{"a long list of words", 900 * time.Millisecond, 20 * time.Millisecond, 1500 * time.Millisecond, 2100 * time.Millisecond},
		{"everything is slow", 3 * time.Second, 3 * time.Second, 5 * time.Second, 7 * time.Second},
	} {
		var p pace
		n := int64(firstLook)
		for i := range 40 {
			took := c.fixed + time.Duration(float64(c.perMillion)*float64(n)/1e6)
			took += took / 20 * time.Duration(i%3-1) // never exactly the same
			if i > 12 && (took < c.least || took > c.most) {
				t.Errorf("%s: step %d looks at %d records and takes %v", c.name, i, n, took)
			}
			n = p.next(n, took)
		}
	}
}
