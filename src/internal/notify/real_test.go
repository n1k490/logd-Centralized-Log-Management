package notify

import (
	"context"
	"os"
	"testing"
	"time"

	"logd/internal/say"
	"logd/internal/watch"
)

// Sends alerts to a real Zabbix server that has the template (pack/zabbix).
func TestRealZabbix(t *testing.T) {
	addr := os.Getenv("LOGD_TEST_ZABBIX")
	if addr == "" {
		t.Skip("LOGD_TEST_ZABBIX is not set")
	}
	x := New()
	x.Words, x.Name, x.Loc = func(string) say.Words { return nil }, func(ip string) string { return ip }, time.UTC
	x.Numbers = func() map[string]string {
		return map[string]string{"logd.version": "test", "logd.alerts": "2", "logd.lines": "15", "logd.errors": "3", "logd.queue": "0", "logd.database": "1", "logd.lost": "0", "logd.disk.free": "55.5"}
	}
	set := Settings{Lang: "en", Zabbix: Zabbix{On: true, Server: addr, Host: "logd"}}
	if _, err := x.Test(context.Background(), ByZabbix, set); err != nil {
		t.Fatal(err)
	}
	var l []value
	for k, v := range x.Numbers() {
		l = append(l, value{Host: "logd", Key: k, Value: v, Clock: time.Now().Unix()})
	}
	if err := set.Zabbix.send(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	var list []waiting
	at := now
	add := func(no int64, kind, host, text string, over bool) {
		c := watch.Change{Alert: watch.Alert{No: no, Kind: kind, Host: host, App: "payments", Start: now - 900_000, End: now, Text: say.T(text), Title: "Payment \"…\" failed | with | signs $1 {HOST.NAME} შეცდომა"}, Over: over}
		list = append(list, waiting{at, c})
	}
	send := func() {
		if err := x.deliver(context.Background(), ByZabbix, set, list, set.to(ByZabbix)); len(err) > 0 {
			t.Fatal(err)
		}
		list, at = nil, at+1 // the next ones come a moment later, still in the same second
	}
	// Some at once, some shortly after. In the end only number 5 stays open.
	no := now / 1000 * 10 // so that every run has new ones
	add(no+1, watch.Errors, "app-1", "420 errors", false)
	add(no+2, watch.Errors, "app-2", "300 errors", false)
	add(no+3, watch.Silent, "db-1", "No logs for 17 minutes", false)
	send()
	add(no+2, watch.Errors, "app-2", "", true)
	add(no+4, watch.Silent, "db-2", "No logs for 20 minutes", false)
	send()
	add(no+1, watch.Errors, "app-1", "", true)
	add(no+5, watch.Silent, "db-3", "No logs for 21 minutes", false)
	add(no+3, watch.Silent, "db-1", "", true)
	send()
	add(no+4, watch.Silent, "db-2", "", true)
	send()
	t.Log("alerts", no+1, "to", no+5)
	set.Zabbix.Host = "nobody"
	if _, err := x.Test(context.Background(), ByZabbix, set); err == nil {
		t.Error("an unknown host was accepted")
	} else {
		t.Log(err)
	}
}
