package store

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

// unpack does in Go what lineSQL does in the database.
func unpack(head string, ts int64) string {
	if head == "" || head[0] != mark {
		return head
	}
	q := 16*(int64(head[1])-2) + int64(head[2]) - 16 - 48
	t := time.UnixMilli(ts + q*15*60*1000).UTC()
	s := t.Format("2006-01-02") + map[byte]string{2: " ", 3: "T"}[head[3]] + t.Format("15:04:05")
	if head[4] != 2 {
		s += string(head[4]) + fmt.Sprintf("%03d", t.Nanosecond()/1e6)
	}
	return s + head[5:]
}

func TestPackHead(t *testing.T) {
	ts := time.Date(2026, 12, 28, 17, 50, 12, 123e6, time.UTC).UnixMilli()
	for head, short := range map[string]bool{
		"2026-12-28 21:50:12,123 ERROR [ge.app.Pay] (default task-1) ": true,
		"2026-12-28 21:50:12.123  INFO 4242 --- [main] g.a.Pay : ":     true,
		"2026-12-28T21:50:12.123+04:00  INFO 4242 --- [main] ":         true,
		"2026-12-28T17:50:12.123Z ":                                    true,
		"2026-12-28T17:50:12.123456Z 12 [Warning] [MY-1] [Server] ":    true, // the digits after the milliseconds stay
		"2026-12-28 21:50:12,123":                                      true,
		"2026-12-29 07:50:12,123 x":                                    true,  // +14:00
		"2026-12-28 05:50:12,123 x":                                    true,  // -12:00
		"2026-12-28 05:35:12,123 x":                                    false, // no such time zone
		"2026-12-28 21:50:12 ERROR ":                                   false, // the milliseconds in ts are not in the text
		"2026-12-28 21:50:12,12 ERROR ":                                false,
		"2026-12-28 21:51:12,123 ERROR ":                               false, // the clock was wrong, so ts is another time
		"[2026-12-28 21:50:12] production.ERROR: ":                     false,
		"21:50:12,123 ERROR [ge.app.Pay] ":                             false,
		"2026-13-28 21:50:12,123 ":                                     false,
		"2026-02-30 21:50:12,123 ":                                     false,
		"2026-12-28 24:50:12,123 ":                                     false,
		"2026-12-2x 21:50:12,123 ":                                     false,
		"":                                                             false, "x": false, "<13>": false,
	} {
		p := string(packHead(nil, head, ts))
		if got := unpack(p, ts); got != head {
			t.Errorf("%q came back as %q", head, got)
		}
		if (len(p) < len(head)) != short {
			t.Errorf("%q: %q", head, p)
		}
	}
	whole := ts - 123
	if p := string(packHead(nil, "2026-12-28 21:50:12 ERROR ", whole)); len(p) > 13 || unpack(p, whole) != "2026-12-28 21:50:12 ERROR " {
		t.Errorf("%q", p)
	}
}

// Every day and any time zone: what is packed must come back to the byte.
func TestPackHeadAlways(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	layouts := []string{"2006-01-02 15:04:05,000", "2006-01-02 15:04:05.000", "2006-01-02T15:04:05.000-07:00", "2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05", "2006-01-02T15:04:05.000000Z07:00"}
	packed := 0
	for i := range 300000 {
		at := time.UnixMilli(r.Int63n(4e12) + 4e11).In(time.FixedZone("", (r.Intn(105)-48)*900))
		head := at.Format(layouts[i%len(layouts)]) + " INFO "
		ts := at.UnixMilli()
		if i%7 == 0 {
			ts += r.Int63n(3e6) // a time that has nothing to do with the text
		}
		p := string(packHead(nil, head, ts))
		if got := unpack(p, ts); got != head {
			t.Fatalf("%q with ts %d came back as %q", head, ts, got)
		}
		if len(p) < len(head) {
			packed++
		}
	}
	if packed < 140000 {
		t.Fatal("only", packed)
	}
	if !strings.Contains(lineSQL, "toUnixTimestamp64Milli(ts)") || strings.Contains(lineSQL, "\n") {
		t.Fatal(lineSQL)
	}
}

func FuzzPackHead(f *testing.F) {
	f.Add("2026-12-28 21:50:12,123 ERROR ", int64(1798480212123))
	f.Fuzz(func(t *testing.T, head string, ts int64) {
		if len(head) > 0 && head[0] == mark || ts < 0 || ts > 1<<42 {
			return
		}
		if got := unpack(string(packHead(nil, head, ts)), ts); got != head {
			t.Fatalf("%q with ts %d came back as %q", head, ts, got)
		}
	})
}

func BenchmarkPackHead(b *testing.B) {
	d := make([]byte, 0, 200)
	for b.Loop() {
		packHead(d[:0], "2026-12-28 21:50:12,123 ERROR [ge.app.Pay] (default task-1) ", 1798480212123)
	}
}
