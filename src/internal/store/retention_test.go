package store

import (
	"testing"
	"time"

	"logd/internal/event"
	"logd/internal/say"
)

var tb = func() *time.Location { l, _ := time.LoadLocation("Asia/Tbilisi"); return l }()

func TestRuleFor(t *testing.T) {
	rules := []Rule{{ID: 1, Hot: 7, Unit: "d", Archive: 90}, {ID: 2, Host: "a", Hot: 1, Unit: "d"}, {ID: 3, App: "nginx", Hot: 24, Unit: "h"}, {ID: 4, Host: "a", App: "nginx", Hot: 2, Unit: "d"}}
	for _, c := range []struct {
		host, app string
		id        uint16
	}{{"x", "jboss", 1}, {"a", "jboss", 2}, {"x", "nginx", 3}, {"a", "nginx", 4}} {
		if r := ruleFor(rules, c.host, c.app); r.ID != c.id {
			t.Errorf("%s/%s: rule %d", c.host, c.app, r.ID)
		}
	}
	if CheckRules(rules) != nil {
		t.Error(CheckRules(rules))
	}
	for name, bad := range map[string][]Rule{
		"none": {}, "no default": {{ID: 2, Hot: 1, Unit: "d", App: "x"}}, "zero": {{ID: 1, Hot: 0, Unit: "d"}}, "unit": {{ID: 1, Hot: 1, Unit: "w"}},
		"long archive": {{ID: 1, Hot: 1, Unit: "d", Archive: 9999}}, "second default": {{ID: 1, Hot: 1, Unit: "d"}, {ID: 2, Hot: 1, Unit: "d"}},
		"twice": {{ID: 1, Hot: 1, Unit: "d"}, {ID: 2, App: "x", Hot: 1, Unit: "d"}, {ID: 3, App: "x", Hot: 1, Unit: "d"}}, "too long": {{ID: 1, Hot: 99999999, Unit: "h"}},
	} {
		if CheckRules(bad) == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
}

func TestPlace(t *testing.T) {
	p := &Placer{Loc: tb}
	p.SetRules([]Rule{{ID: 1, Hot: 7, Unit: "d", Archive: 90}, {ID: 2, App: "nginx", Hot: 24, Unit: "h"}, {ID: 3, App: "x", Hot: 24, Unit: "h", Archive: 5}})
	at := func(h, m int) int64 { return time.Date(2026, 12, 28, h, m, 7, 9, tb).UnixMilli() }
	for _, c := range []struct {
		app  string
		recv int64
		want Place
	}{
		{"jboss", at(3, 30), Place{1, uint32(time.Date(2026, 12, 28, 0, 0, 0, 0, tb).Unix()), 24}}, // the day starts at midnight in Tbilisi, not at 04:00
		{"jboss", at(23, 59), Place{1, uint32(time.Date(2026, 12, 28, 0, 0, 0, 0, tb).Unix()), 24}},
		{"nginx", at(3, 30), Place{2, uint32(time.Date(2026, 12, 28, 3, 0, 0, 0, tb).Unix()), 1}},
		{"nginx", at(4, 0), Place{2, uint32(time.Date(2026, 12, 28, 4, 0, 0, 0, tb).Unix()), 1}},
		{"x", at(4, 0), Place{3, uint32(time.Date(2026, 12, 28, 0, 0, 0, 0, tb).Unix()), 24}},
	} {
		if got := p.Place(&event.Event{Host: "h", App: c.app, Recv: c.recv}); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.app, got, c.want)
		}
	}
}

func TestPlan(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 50, 0, 0, tb)
	day := func(n int) time.Time { return time.Date(2026, 12, 28-n, 0, 0, 0, 0, tb) }
	hour := func(n int) time.Time { return time.Date(2026, 12, 28, 21-n, 0, 0, 0, tb) }
	rules := []Rule{{ID: 1, Hot: 7, Unit: "d", Archive: 90}, {ID: 2, App: "nginx", Hot: 24, Unit: "h"}}
	var parts []Part
	for i := range 110 {
		parts = append(parts, Part{Policy: 1, From: day(i), Step: 24, Bytes: 1}, Part{Policy: 1, From: day(i), Step: 24, Archive: true, Bytes: 1})
	}
	for i := range 60 {
		parts = append(parts, Part{Policy: 2, From: hour(i), Step: 1, Bytes: 1})
	}
	move, drop := Plan(parts, rules, now, tb)
	var keepHot, keepArc, keepHour int
	gone := map[Part]bool{}
	for _, p := range append(move, drop...) {
		gone[p] = true
	}
	oldest := now
	for _, p := range parts {
		if gone[p] {
			continue
		}
		switch {
		case p.Policy == 2:
			keepHour++
			if p.From.Before(oldest) {
				oldest = p.From
			}
		case p.Archive:
			keepArc++
		default:
			keepHot++
		}
	}
	// today and the 7 full days before it stay fast; "24 hours" keeps 24 to 25 hours
	if keepHot != 8 || len(move) != 90 || keepHour != 25 || now.Sub(oldest) < 24*time.Hour || now.Sub(oldest) >= 25*time.Hour {
		t.Errorf("hot %d, to archive %d, hours %d, oldest %v", keepHot, len(move), keepHour, now.Sub(oldest))
	}
	if keepArc != 98 { // everything younger than 97 days, the copies of the fast days included
		t.Errorf("archive days kept: %d", keepArc)
	}
	// a deleted exception falls back to the default
	if m, d := Plan([]Part{{Policy: 77, From: day(3), Step: 24}, {Policy: 77, From: day(20), Step: 24}}, rules, now, tb); len(m) != 1 || len(d) != 0 {
		t.Error("unknown rule:", m, d)
	}
	// archive switched off: the archive goes too
	if _, d := Plan([]Part{{Policy: 1, From: day(20), Step: 24, Archive: true}}, []Rule{{ID: 1, Hot: 7, Unit: "d"}}, now, tb); len(d) != 1 {
		t.Error("archive must go")
	}
}

func TestVictims(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 50, 0, 0, tb)
	day := func(n int) time.Time { return time.Date(2026, 12, 28-n, 0, 0, 0, 0, tb) }
	parts := []Part{{From: day(0), Step: 24, Bytes: 10}, {From: day(1), Step: 24, Bytes: 10}, {From: day(2), Step: 24, Bytes: 10}, {From: day(9), Step: 24, Bytes: 10, Archive: true}, {From: day(8), Step: 24, Bytes: 10, Archive: true}}
	if v := Victims(parts, 15, true, true, now, tb); len(v) != 2 || !v[0].From.Equal(day(9)) || !v[1].From.Equal(day(8)) {
		t.Errorf("%+v", v)
	}
	if v := Victims(parts, 1000, true, true, now, tb); len(v) != 3 {
		t.Errorf("the last day must stay: %+v", v)
	}
	if v := Victims(parts, 1000, true, false, now, tb); len(v) != 1 || v[0].Archive {
		t.Errorf("%+v", v)
	}
}

func TestParsePart(t *testing.T) {
	p, ok := parsePart(`(1,\'2026-12-27 20:00:00\',24)`)
	if !ok || p.Policy != 1 || p.Step != 24 || !p.From.Equal(time.Date(2026, 12, 28, 0, 0, 0, 0, tb)) {
		t.Error(p, ok)
	}
	if _, ok := parsePart("(1,24)"); ok {
		t.Error("must fail")
	}
}

// A wrong clock must not delete anything.
func TestCalm(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	evening := now.Add(10 * time.Hour) // the newest day ends in the evening
	var c calm
	at := func(clock time.Duration, watch time.Duration, newest time.Time, want time.Duration) {
		t.Helper()
		if w := c.wait(now.Add(clock), watch, newest); w != want {
			t.Errorf("waits %v, want %v", w, want)
		}
	}
	const y = 365 * 24 * time.Hour
	at(0, 0, evening, 0)
	at(5*time.Minute, 5*time.Minute, evening, 0)
	at(24*time.Hour, 24*time.Hour, evening, 0)                                 // a long archive job
	at(24*time.Hour+30*time.Minute, 24*time.Hour+time.Minute, evening, 0)      // a small correction
	at(y, 25*time.Hour, evening, time.Hour)                                    // somebody has typed the wrong year
	at(y+20*time.Minute, 25*time.Hour+20*time.Minute, evening, 40*time.Minute) // still wrong
	at(26*time.Hour, 26*time.Hour, evening, time.Hour)                         // corrected, that is a jump again
	at(27*time.Hour+time.Minute, 27*time.Hour+time.Minute, evening, 0)

	c = calm{} // a start far away from the stored logs
	at(400*24*time.Hour, 0, evening, time.Hour)
	at(400*24*time.Hour+61*time.Minute, 61*time.Minute, evening, 0) // it really was off for so long
	c = calm{}                                                      // the first start, nothing is stored
	at(0, 0, time.Time{}, 0)
}

func TestExplain(t *testing.T) {
	for want, x := range map[string]*say.Text{
		"Less than 5% of the disk (default) is free, and there are no old logs left to delete. Something else fills the disk, or one day of logs is too much for it.": explain(tight{"default", 5}, tight{"default", 5}, jumped{}),
		"The server clock is 5 hours away from the newest logs. If the clock is wrong, correct it: nothing is deleted or archived for 60 min.":                        explain(jumped{-5 * time.Hour, time.Hour}, tight{}, jumped{-5 * time.Hour, time.Hour}),
		"The server clock is 29 days away from the newest logs. If the clock is wrong, correct it: nothing is deleted or archived for 1 min.":                         explain(jumped{29 * 24 * time.Hour, time.Second}, tight{}, jumped{29 * 24 * time.Hour, time.Second}),
		"Error: Code: 1": explain(&Error{1, "Code: 1"}, tight{}, jumped{}),
	} {
		if x.String() != want {
			t.Errorf("\n got %s\nwant %s", x, want)
		}
	}
}
