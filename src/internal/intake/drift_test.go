package intake

import (
	"testing"
	"time"
)

func TestDrift(t *testing.T) {
	start := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	const s, m, h = time.Second, time.Minute, time.Hour
	type step struct {
		after, lag time.Duration
		late       bool
	}
	for name, l := range map[string][]step{
		"usual":                     {{0, 0, false}, {h, 30 * s, false}, {2 * h, 0, false}},
		"break of the network":      {{0, 0, false}, {3 * h, 3 * h, true}, {3*h + s, 2 * h, true}, {3*h + 5*s, 5 * m, true}, {3*h + 6*s, s, false}},
		"time of another zone":      {{0, 4*h + s, false}, {h, 4 * h, false}, {5 * h, 5 * h, true}, {5*h + 5*s, 4*h + 3*s, false}},
		"last week comes first":     {{0, 170*h + 7*m, true}, {s, 99*h + 3*m, true}, {5 * s, 15*h + m, true}, {9 * s, 5 * m, false}, {h, 0, false}, {2 * h, 7 * m, true}},
		"clock is behind":           {{0, 25*m + 30*s, true}, {m, 25*m + 31*s, true}, {4 * m, 25*m + 29*s, false}, {h, 25*m + 30*s, false}},
		"clock was set back":        {{0, 0, false}, {h, 5 * m, true}, {h + m, 5 * m, true}, {h + 4*m, 5 * m, false}, {2 * h, 5 * m, false}},
		"clock was ahead":           {{0, -9 * m, false}, {h, 0, true}, {h + 4*m, 0, false}},
		"slow, but not all at once": {{0, 0, false}, {h, h, true}, {h + m, 59 * m, true}, {h + 5*m, 55 * m, true}, {h + 9*m, 51 * m, true}},
	} {
		var d drift
		for i, x := range l {
			if got := d.late(x.lag, start.Add(x.after)); got != x.late {
				t.Errorf("%s, step %d: late is %v", name, i, got)
			}
		}
	}
}
