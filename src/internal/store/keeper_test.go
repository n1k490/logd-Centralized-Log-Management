package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"logd/internal/event"
)

// Ten days in the life of the retention job, with everything that can go wrong on the way. After every day the tables must hold
// exactly the logs that the rules want, every one once, and the table of numbers must fit to them.
func TestKeeper(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	loc, _ := time.LoadLocation("Asia/Tbilisi")
	r := nasty{rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 4))}
	rules := []Rule{{ID: 1, Hot: 2, Unit: "d", Archive: 3}}
	w := &Writer{DB: db}
	k := &Keeper{W: w, Rules: func() []Rule { return rules }, Loc: loc}
	name := db.Name

	type stored struct {
		*event.Event
		part time.Time
	}
	all := map[uint64]stored{}
	id := uint64(0)
	today := time.Now().In(loc)
	day0 := time.Date(today.Year(), today.Month(), today.Day()-12, 0, 0, 0, 0, loc)
	put := func(day time.Time, n int) {
		t.Helper()
		var b TextBlock
		for range n {
			id++
			e := r.event(id, day.UnixMilli()+r.Int64N(86400_000))
			b.Add(e, Place{Policy: 1, Part: uint32(day.Unix()), Step: 24})
			all[id] = stored{e, day}
		}
		if err := db.Insert(ctx, fmt.Sprint("t", id), [][]byte{b.Native()}); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string) {
		t.Helper()
		if err := db.Exec(ctx, sql, map[string]string{"mutations_sync": "1"}); err != nil {
			t.Fatal(sql, err)
		}
	}
	of := func(day time.Time) string { return fmt.Sprintf("part = toDateTime(%d, 'UTC')", day.Unix()) }
	ids := func(table string) (out []uint64) {
		t.Helper()
		rows, err := db.Rows(ctx, "SELECT id FROM "+name+"."+table+" ORDER BY id", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range rows {
			n, _ := strconv.ParseUint(x[0], 10, 64)
			out = append(out, n)
		}
		return out
	}
	wrongNumbers := func() string {
		t.Helper()
		for _, x := range [][3]string{{"counts", "minute, host, app, facility, level", ""}, {"faults", "minute, fault, host, app, level", " WHERE fault != 0"}} {
			by := " GROUP BY " + x[1]
			rows, err := db.Rows(ctx, "SELECT count(), sum(abs(n)) FROM (SELECT "+x[1]+", sum(n) AS n FROM (SELECT "+x[1]+", toInt64(sum(n)) AS n FROM "+name+"."+x[0]+by+
				" UNION ALL SELECT toStartOfMinute(ts) AS "+x[1]+", -toInt64(count()) AS n FROM "+name+".logs"+x[2]+by+
				" UNION ALL SELECT toStartOfMinute(ts) AS "+x[1]+", -toInt64(count()) AS n FROM "+name+".logs_archive"+x[2]+by+")"+by+") WHERE n != 0", nil)
			if err != nil {
				t.Fatal(err)
			}
			if rows[0][0] != "0" {
				return x[0] + fmt.Sprint(rows[0])
			}
		}
		return ""
	}
	run := func(now time.Time) {
		t.Helper()
		k.calm = calm{} // the days go by faster here than on the clock
		if err := k.Run(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, now time.Time) {
		t.Helper()
		var hot, archive []uint64
		for i, x := range all {
			switch age := now.Sub(partEnd(x.part, 24, loc)); {
			case age < 2*24*time.Hour:
				hot = append(hot, i)
			case age < 5*24*time.Hour:
				archive = append(archive, i)
			default:
				delete(all, i)
			}
		}
		slices.Sort(hot)
		slices.Sort(archive)
		if got := ids("logs"); !slices.Equal(got, hot) {
			t.Fatalf("%s: %d records in the fast table, want %d", what, len(got), len(hot))
		}
		if got := ids("logs_archive"); !slices.Equal(got, archive) {
			t.Fatalf("%s: %d records in the archive, want %d", what, len(got), len(archive))
		}
		if got := ids("logs_moving"); len(got) > 0 {
			t.Fatalf("%s: %d records are left where the copies are made", what, len(got))
		}
		if s := wrongNumbers(); s != "" {
			t.Fatalf("%s: the numbers are wrong: %s", what, s)
		}
	}
	for d := range 10 {
		day := day0.AddDate(0, 0, d)
		next := day0.AddDate(0, 0, d-2) // this day has to go to the archive tonight
		now := day.Add(25 * time.Hour)
		put(day, 1500)
		if d >= 2 {
			switch d {
			case 3: // logd was stopped in the middle of a copy
				exec("INSERT INTO " + name + ".logs_moving SELECT * FROM " + name + ".logs WHERE " + of(next) + " LIMIT 300")
			case 4: // or right after the copy
				exec("INSERT INTO " + name + ".logs_moving SELECT * FROM " + name + ".logs WHERE " + of(next))
			case 5: // or before the original was deleted
				exec("INSERT INTO " + name + ".logs_archive SELECT * FROM " + name + ".logs WHERE " + of(next))
			case 6: // logs of a day that is in the archive already come late
				put(day0.AddDate(0, 0, d-3), 40)
				put(day0.AddDate(0, 0, d-4), 1)
			case 7: // and logd was stopped after they had got there
				put(day0.AddDate(0, 0, d-3), 40)
				exec("INSERT INTO " + name + ".logs_archive SELECT * FROM " + name + ".logs WHERE " + of(day0.AddDate(0, 0, d-3)))
			}
		}
		run(now)
		check(fmt.Sprint("day ", d), now)
		if d == 8 { // somebody deletes logs by hand
			n := 0
			for i, x := range all {
				if x.Host == "10.0.0.1" && !x.part.Equal(day) {
					delete(all, i)
					n++
				}
			}
			for _, table := range []string{"logs", "logs_archive"} {
				exec("ALTER TABLE " + name + "." + table + " DELETE WHERE host = '10.0.0.1' AND NOT " + of(day))
			}
			if wrongNumbers() == "" {
				t.Fatal("this test does not work")
			}
			run(now.Add(5 * time.Minute))
			run(now.Add(10 * time.Minute))
			check("deleted by hand", now)
		}
	}
	// a shorter time for the archive counts at once, and without an archive everything old goes
	now := day0.AddDate(0, 0, 9).Add(26 * time.Hour)
	rules = []Rule{{ID: 1, Hot: 24, Unit: "h", Archive: 0}}
	run(now)
	for i, x := range all {
		if now.Sub(partEnd(x.part, 24, loc)) >= 24*time.Hour {
			delete(all, i)
		}
	}
	if got := ids("logs"); len(got) != len(all) || len(ids("logs_archive")) != 0 || wrongNumbers() != "" {
		t.Fatalf("%d records are left, want %d; %d in the archive; %s", len(got), len(all), len(ids("logs_archive")), wrongNumbers())
	}
}
