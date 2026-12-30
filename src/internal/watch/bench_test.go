package watch

import (
	"fmt"
	"testing"
	"time"

	"logd/internal/event"
)

// What the own rules of the user cost for every record.
func BenchmarkOwnRules(b *testing.B) {
	now := time.Now().UnixMilli()
	var evs []*event.Event
	for i := range 1000 {
		evs = append(evs, &event.Event{TS: now, Recv: now, Host: "10.20.40.80", App: []string{"jboss", "nginx"}[i%2], Level: event.Level(2 + i%3),
			Msg: fmt.Sprintf("2026-12-28 21:50:12,%03d INFO  [ge.bank.payment.PaymentService] (default task-%d) Payment %d accepted, amount %d GEL, customer %d, answer after %d ms", i, i%60, i*7919, i*3, i*31, i%900)})
	}
	for _, n := range []int{0, 1, 10, 50} {
		b.Run(fmt.Sprint(n, " rules"), func(b *testing.B) {
			var o own
			var l []Rule
			for i := range n {
				q := []string{"q=OutOfMemoryError", "q=%22No+space+left%22&lv=45", "q=login+failed&src=10.20.40.80%7Cjboss", "q=refused+%7C+timeout", "q=deadlock%5Cs%2B%5Cd%2B&re=1"}[i%5]
				l = append(l, Rule{No: i + 1, Name: "x", Query: q, Count: 1, Minutes: 5})
			}
			o.set(l, nil)
			for b.Loop() {
				o.take(evs)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/1000, "ns/record")
		})
	}
}
