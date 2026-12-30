package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"logd/internal/say"
)

// Part is one partition of a table: the logs of one rule for one hour or one day.
type Part struct {
	Archive bool
	Policy  uint16
	From    time.Time
	Step    uint8
	Rows    int64
	Bytes   int64
}

// End is the moment after which no record of the partition was received.
func (p Part) End(loc *time.Location) time.Time { return partEnd(p.From, p.Step, loc) }

func (p Part) key() string {
	return fmt.Sprintf("(%d, toDateTime(%d, 'UTC'), %d)", p.Policy, p.From.Unix(), p.Step)
}

func (p Part) where() string {
	return fmt.Sprintf("policy = %d AND part = toDateTime(%d, 'UTC') AND step = %d", p.Policy, p.From.Unix(), p.Step)
}

// Plan says what has to move to the archive and what has to go, by the given rules.
func Plan(parts []Part, rules []Rule, now time.Time, loc *time.Location) (move, drop []Part) {
	for _, p := range parts {
		r := ruleByID(rules, p.Policy)
		age := now.Sub(p.End(loc)) // of the youngest record
		switch {
		case p.Archive && (r.Archive == 0 || age >= r.total()):
			drop = append(drop, p)
		case p.Archive || age < r.hot():
		case r.Archive > 0 && age < r.total():
			move = append(move, p)
		default:
			drop = append(drop, p)
		}
	}
	return move, drop
}

// Disk is one disk that ClickHouse uses.
type Disk struct {
	Name    string `json:"name"`
	Total   int64  `json:"total"`
	Free    int64  `json:"free"`
	Hot     int64  `json:"hot"`     // used by the fast table
	Archive int64  `json:"archive"` // used by the archive
}

// Keeper applies the rules: it moves old logs to the archive and deletes what is too old.
type Keeper struct {
	W       *Writer
	Rules   func() []Rule
	Loc     *time.Location
	MinFree int // percent of the disk, see Config.DiskMinFree

	mu   sync.Mutex // one run at a time
	wake chan struct{}
	calm calm
	held map[string]time.Time // disks where a running search still holds the files of deleted logs, so the room comes a bit later

	odd sync.Map          // partitions with a strange name, for the log
	off map[string]string // partitions whose numbers were wrong at the last look

	note   sync.Mutex
	early  *say.Text // what was deleted early because the disk was nearly full
	busy   string    // what the archive job does right now
	failed *say.Text
	index  float64 // how far the new indexes for logs of an earlier version are, 1: complete
}

func (k *Keeper) Start(ctx context.Context) {
	k.wake = make(chan struct{}, 1)
	go k.upgrade(ctx)
	go func() {
		t := time.NewTimer(15 * time.Second)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-k.wake:
			}
			if k.W.ready.Load() { // also when inserts fail: perhaps because the disk is full
				err := k.Run(ctx, time.Now())
				var t tight
				var j jumped
				if err != nil && !answered(err) && !errors.As(err, &t) && !errors.As(err, &j) && !k.W.State().Alive {
					err = nil // the database is off, that is known already
				}
				if err != nil && ctx.Err() == nil {
					log.Printf("retention: %v", err)
				}
				k.note.Lock()
				k.busy, k.failed = "", nil
				if err != nil {
					k.failed = explain(err, t, j)
				}
				k.note.Unlock()
			}
			t.Reset(5 * time.Minute)
		}
	}()
}

// upgrade looks after the tables of an earlier version until they have the new indexes.
func (k *Keeper) upgrade(ctx context.Context) {
	last := ""
	for ctx.Err() == nil {
		if k.W.ready.Load() {
			done, err := k.W.DB.upgrade(ctx)
			k.note.Lock()
			k.index = done
			k.note.Unlock()
			if err == nil && done == 1 {
				return
			}
			if err != nil && err.Error() != last {
				last = err.Error()
				log.Printf("database: new indexes: %v", err)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
}

// Indexed tells how far the new indexes for logs of an earlier version are: from 0 to 1.
func (k *Keeper) Indexed() float64 {
	if l := k.W.DB.layout.Load(); l != nil && l.hot && l.archive {
		return 1
	}
	k.note.Lock()
	defer k.note.Unlock()
	return min(k.index, 0.99)
}

// explain finds the words for the status page.
func explain(err error, t tight, j jumped) *say.Text {
	x := say.T("Error: {0}", err.Error())
	hours, minutes := int(j.by.Abs().Hours()), int((j.wait+time.Minute-1)/time.Minute)
	switch {
	case t.disk != "":
		x = say.T("Less than {0}% of the disk ({1}) is free, and there are no old logs left to delete. Something else fills the disk, or one day of logs is too much for it.", t.free, t.disk)
	case j.by != 0 && hours < 48:
		x = say.T("The server clock is {0} hours away from the newest logs. If the clock is wrong, correct it: nothing is deleted or archived for {1} min.", hours, minutes)
	case j.by != 0:
		x = say.T("The server clock is {0} days away from the newest logs. If the clock is wrong, correct it: nothing is deleted or archived for {1} min.", hours/24, minutes)
	}
	return &x
}

// Wake starts a run now, for example after the rules have changed.
func (k *Keeper) Wake() { signal(k.wake) }

// Notes returns texts for the status page.
func (k *Keeper) Notes() (early *say.Text, busy string, failed *say.Text) {
	k.note.Lock()
	defer k.note.Unlock()
	return k.early, k.busy, k.failed
}

func (k *Keeper) say(s string) {
	k.note.Lock()
	k.busy = s
	k.note.Unlock()
}

// Parts lists all partitions of both tables.
func (k *Keeper) Parts(ctx context.Context) ([]Part, error) {
	rows, err := k.W.DB.Rows(ctx, `SELECT table, partition, sum(rows), sum(bytes_on_disk) FROM system.parts
		WHERE active AND rows > 0 AND database = {db:String} AND table IN ('logs', 'logs_archive') GROUP BY table, partition`, map[string]string{"db": k.W.DB.Name})
	if err != nil {
		return nil, err
	}
	var out []Part
	for _, r := range rows {
		p, ok := parsePart(r[1])
		if !ok { // put there by hand; it must not stop the rest
			if _, told := k.odd.LoadOrStore(r[1], true); !told {
				log.Printf("retention: the partition %s is not from logd and stays for ever", r[1])
			}
			continue
		}
		p.Archive = r[0] == "logs_archive"
		p.Rows, _ = strconv.ParseInt(r[2], 10, 64)
		p.Bytes, _ = strconv.ParseInt(r[3], 10, 64)
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Part) int { return a.From.Compare(b.From) })
	return out, nil
}

// (1,'2026-12-28 20:00:00',24), the time is UTC
func parsePart(s string) (p Part, ok bool) {
	f := strings.Split(strings.Trim(strings.ReplaceAll(s, `\'`, `'`), "()"), ",")
	if len(f) != 3 {
		return p, false
	}
	id, e1 := strconv.ParseUint(strings.TrimSpace(f[0]), 10, 16)
	from, e2 := time.ParseInLocation("2006-01-02 15:04:05", strings.Trim(f[1], " '"), time.UTC)
	step, e3 := strconv.ParseUint(strings.TrimSpace(f[2]), 10, 8)
	return Part{Policy: uint16(id), From: from, Step: uint8(step)}, e1 == nil && e2 == nil && e3 == nil && (step == 1 || step == 24)
}

func tableOf(archive bool) string {
	if archive {
		return "logs_archive"
	}
	return "logs"
}

func (k *Keeper) drop(ctx context.Context, p Part) error {
	return k.W.DB.Exec(ctx, "ALTER TABLE "+k.W.DB.Name+"."+tableOf(p.Archive)+" DROP PARTITION "+p.key(), map[string]string{"max_partition_size_to_drop": "0"})
}

// calm protects against a wrong clock. With a clock that is years ahead every log looks too old, and what is deleted never comes back.
// So after a jump nothing happens for an hour. Until then the clock is right again or somebody has seen the message.
type calm struct {
	last  time.Time     // the clock at the last look
	watch time.Duration // a stopwatch at the same moment, it never jumps
	until time.Duration // of the stopwatch
	jump  time.Duration
}

const (
	calmTime = time.Hour
	bigJump  = time.Hour
	bigGap   = 48 * time.Hour
)

// wait says how long to do nothing. newest is the end of the newest stored logs.
func (c *calm) wait(now time.Time, watch time.Duration, newest time.Time) time.Duration {
	now = now.Round(0) // only the clock on the wall
	jump := time.Duration(0)
	if c.last.IsZero() { // after a start only the stored logs can tell: is the clock far away from them?
		if !newest.IsZero() && now.Sub(newest) > bigGap {
			jump = now.Sub(newest)
		}
	} else if d := now.Sub(c.last) - (watch - c.watch); d.Abs() > bigJump {
		jump = d
	}
	c.last, c.watch = now, watch
	if jump != 0 {
		c.jump, c.until = jump, watch+calmTime
	}
	return max(0, c.until-watch)
}

var started = time.Now()

type jumped struct{ by, wait time.Duration }

func (j jumped) Error() string {
	return fmt.Sprintf("the clock is %v away from the last logs, so nothing is moved or deleted for %v", j.by.Round(time.Minute), j.wait.Round(time.Minute))
}

// Run does everything that is due.
func (k *Keeper) Run(ctx context.Context, now time.Time) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	counted, err := k.counted(ctx) // before the logs, so that nothing new can look like something old
	if err != nil {
		return err
	}
	parts, err := k.Parts(ctx)
	if err != nil {
		return err
	}
	var newest time.Time
	for _, p := range parts {
		if e := p.End(k.Loc); e.After(newest) {
			newest = e
		}
	}
	if w := k.calm.wait(now, time.Since(started), newest); w > 0 {
		return jumped{k.calm.jump, w}
	}
	move, drop := Plan(parts, k.Rules(), now, k.Loc)
	for _, p := range drop {
		if err := k.drop(ctx, p); err != nil {
			return err
		}
		log.Printf("retention: deleted %d records of %s from %s (rule %d, %s)", p.Rows, p.From.In(k.Loc).Format("2006-01-02 15:04"), tableOf(p.Archive), p.Policy, size(p.Bytes))
	}
	if k.W.DB.upgrading() {
		move = nil // the archive is not ready for new logs yet
	}
	// Moving also makes room, so it comes before the guard. But a long move must not fill the disk meanwhile.
	for _, p := range move {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		k.say(fmt.Sprintf("%s, %s", p.From.In(k.Loc).Format("2006-01-02"), size(p.Bytes)))
		err := k.archive(ctx, p)
		if noSpace(err) { // the oldest logs of the archive make room for the newer ones
			if err = k.guard(ctx, now, 1, p.Bytes); err != nil {
				return err
			}
			if err = k.archive(ctx, p); noSpace(err) {
				log.Printf("retention: no room for the archive of %s yet", p.From.In(k.Loc).Format("2006-01-02"))
				break
			}
		}
		if err != nil {
			return fmt.Errorf("archive of %s: %w", p.From.In(k.Loc).Format("2006-01-02"), err)
		}
		if err := k.guard(ctx, now, 2, 0); err != nil && !errors.As(err, &tight{}) {
			return err
		}
	}
	full := k.guard(ctx, now, 1, 0)
	if err := k.forget(ctx, counted, now); err != nil {
		return err
	}
	if err := k.recount(ctx); err != nil {
		return err
	}
	return full
}

// counted lists the partitions of the tables with the numbers.
func (k *Keeper) counted(ctx context.Context) (out map[string][]Part, err error) {
	rows, err := k.W.DB.Rows(ctx, "SELECT DISTINCT table, partition FROM system.parts WHERE active AND rows > 0 AND database = {db:String} AND table IN ('counts', 'faults')", map[string]string{"db": k.W.DB.Name})
	out = map[string][]Part{}
	for _, r := range rows {
		if p, ok := parsePart(r[1]); ok {
			out[r[0]] = append(out[r[0]], p)
		}
	}
	return out, err
}

// forget deletes the numbers of logs that are not there any more.
func (k *Keeper) forget(ctx context.Context, counted map[string][]Part, now time.Time) error {
	parts, err := k.Parts(ctx)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, p := range parts {
		have[p.key()] = true
	}
	for table, list := range counted {
		for _, p := range list {
			if have[p.key()] || now.Sub(p.End(k.Loc)).Abs() < time.Hour { // the last hour may just be on its way
				continue
			}
			if err := k.W.DB.Exec(ctx, "ALTER TABLE "+k.W.DB.Name+"."+table+" DROP PARTITION "+p.key(), nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// recount compares the numbers with the logs. They differ for example after somebody has deleted logs by hand.
// If the difference is still the same after five minutes, that part is counted again.
func (k *Keeper) recount(ctx context.Context) error {
	db, parts := k.W.DB, map[string]Part{}
	ask := func(from string) (map[string]string, error) { // this costs almost nothing, the database knows the numbers of its pieces
		rows, err := db.Rows(ctx, "SELECT policy, toString(part), step, sum(n) FROM ("+from+") GROUP BY policy, part, step", nil)
		out := map[string]string{}
		for _, r := range rows {
			if p, ok := parsePart("(" + r[0] + ",'" + r[1] + "'," + r[2] + ")"); ok {
				out[p.key()], parts[p.key()] = r[3], p
			}
		}
		return out, err
	}
	logs := func(t string) string {
		return "SELECT policy, part, step, count() AS n FROM " + db.Name + "." + t + " GROUP BY policy, part, step"
	}
	have, err := ask(logs("logs") + " UNION ALL " + logs("logs_archive"))
	if err != nil {
		return err
	}
	said, err := ask("SELECT policy, part, step, n FROM " + db.Name + ".counts")
	if err != nil {
		return err
	}
	off := map[string]string{}
	for id, n := range have {
		if said[id] == n {
			continue
		}
		if off[id] = n + "/" + said[id]; k.off[id] != off[id] {
			continue
		}
		p := parts[id]
		for _, x := range []numbers{counts, faults} {
			if err := db.countAgain(ctx, x, p.where(), func() string {
				if r, err := db.Rows(ctx, "SELECT count() FROM "+db.Name+"."+x.name+"_new", nil); err == nil && r[0][0] == "0" { // ClickHouse does not replace something by nothing
					return "ALTER TABLE " + db.Name + "." + x.name + " DROP PARTITION " + p.key()
				}
				return "ALTER TABLE " + db.Name + "." + x.name + " REPLACE PARTITION " + p.key() + " FROM " + db.Name + "." + x.name + "_new"
			}); err != nil {
				return err
			}
		}
		log.Printf("retention: %s had numbers for %s records instead of %s, they were counted again", p.From.In(k.Loc).Format("2006-01-02 15:04"), cmp.Or(said[id], "0"), n)
	}
	k.off = off
	return nil
}

func (k *Keeper) sum(ctx context.Context, table, where string) (string, error) {
	r, err := k.W.DB.Rows(ctx, "SELECT count(), groupBitXor(cityHash64(id, ts, recv, host, hostname, app, facility, level, logger, body, head, msg, fault)) FROM "+k.W.DB.Name+"."+table+" WHERE "+where, nil)
	if err != nil || len(r) != 1 {
		return "", fmt.Errorf("cannot count %s: %v", table, err)
	}
	return strings.Join(r[0], "/"), nil
}

// archive moves one partition. The copy is made in a table of its own, so a search never sees half of it, and it gets into the archive
// at once and only if it is equal to the original. Then the original is deleted.
func (k *Keeper) archive(ctx context.Context, p Part) error {
	db := k.W.DB
	// an earlier copy may still be running inside ClickHouse, if logd was restarted meanwhile
	if r, err := db.Rows(ctx, "SELECT count() FROM system.processes WHERE query_id LIKE 'logd-archive-%'", nil); err != nil {
		return err
	} else if r[0][0] != "0" {
		return nil // the next run looks again
	}
	start := time.Now()
	want, err := k.sum(ctx, "logs", p.where())
	if err != nil {
		return err
	}
	if done, err := k.archived(ctx, p, want); err != nil {
		return err
	} else if done { // the last run was cut off right before its last step
		return k.drop(ctx, p)
	}
	have, err := k.sum(ctx, "logs_moving", p.where())
	if err != nil {
		return err
	}
	clear := func() error {
		return db.Exec(ctx, "ALTER TABLE "+db.Name+".logs_moving DROP PARTITION "+p.key(), map[string]string{"max_partition_size_to_drop": "0"})
	}
	if have != want {
		if !strings.HasPrefix(have, "0/") { // an incomplete copy
			if err := clear(); err != nil {
				return err
			}
		}
		threads := strconv.Itoa(max(1, runtime.NumCPU()/2)) // the other half is for the people who search
		if err := db.Exec(ctx, "INSERT INTO "+db.Name+".logs_moving SELECT * FROM "+db.Name+".logs WHERE "+p.where(), map[string]string{
			"query_id": fmt.Sprintf("logd-archive-%d", start.UnixNano()), "max_threads": threads, "max_insert_threads": threads, "max_execution_time": "0", "wait_end_of_query": "1",
			"min_free_disk_ratio_to_perform_insert": ratio(2 * db.Reserve), // new logs are more important than the archive
		}); err != nil {
			if answered(err) { // the copy has stopped, so its first part is only in the way
				clear()
			}
			return err
		}
		if have, err = k.sum(ctx, "logs_moving", p.where()); err != nil {
			return err
		}
		if have != want {
			return fmt.Errorf("the copy differs from the original (%s, %s), nothing was deleted", have, want)
		}
	}
	if err := db.change(func() error {
		if err := db.Exec(ctx, "ALTER TABLE "+db.Name+".logs_moving MOVE PARTITION "+p.key()+" TO TABLE "+db.Name+".logs_archive", nil); err != nil {
			return err
		}
		return k.drop(ctx, p)
	}); err != nil {
		return err
	}
	log.Printf("retention: moved %d records of %s to the archive in %v", p.Rows, p.From.In(k.Loc).Format("2006-01-02"), time.Since(start).Round(time.Millisecond))
	return nil
}

// archived tells whether the archive already has everything of a partition. It may also have other logs of the same day:
// late ones are stored after the day was archived, for example because the clock was wrong for a moment. They are added later.
func (k *Keeper) archived(ctx context.Context, p Part, want string) (bool, error) {
	have, err := k.sum(ctx, "logs_archive", p.where())
	if err != nil || have == want || strings.HasPrefix(have, "0/") {
		return have == want, err
	}
	if p.Rows > 20e6 {
		return false, nil // too many for a comparison one by one; and they cannot all be late
	}
	const cols = "(id, ts, host, app)"
	name := k.W.DB.Name
	r, err := k.W.DB.Rows(ctx, "SELECT count() FROM "+name+".logs_archive WHERE "+p.where()+" AND "+cols+" IN (SELECT id, ts, host, app FROM "+name+".logs WHERE "+p.where()+")", nil)
	if err != nil {
		return false, err
	}
	n, _, _ := strings.Cut(want, "/")
	return r[0][0] == n, nil
}

// Disks returns the disks behind both tables.
func (k *Keeper) Disks(ctx context.Context) ([]Disk, error) {
	rows, err := k.W.DB.Rows(ctx, `SELECT name, total_space, unreserved_space,
		(SELECT sum(bytes_on_disk) FROM system.parts WHERE active AND database = {db:String} AND table = 'logs' AND disk_name = d.name),
		(SELECT sum(bytes_on_disk) FROM system.parts WHERE active AND database = {db:String} AND table IN ('logs_archive', 'logs_moving') AND disk_name = d.name)
		FROM system.disks d WHERE name IN (SELECT arrayJoin(disks) FROM system.storage_policies WHERE policy_name IN
			(SELECT storage_policy FROM system.tables WHERE database = {db:String} AND name IN ('logs', 'logs_archive'))) ORDER BY name = 'default' DESC, name`, map[string]string{"db": k.W.DB.Name})
	if err != nil {
		return nil, err
	}
	var out []Disk
	for _, r := range rows {
		d := Disk{Name: r[0]}
		for i, to := range []*int64{&d.Total, &d.Free, &d.Hot, &d.Archive} {
			*to, _ = strconv.ParseInt(r[i+1], 10, 64)
		}
		out = append(out, d)
	}
	return out, nil
}

// guard deletes the oldest logs before their time when a disk is nearly full. Otherwise new logs could not be stored at all.
// The last 24 hours always stay. part divides the limit: during a longer work only real danger counts.
// The disk of the archive gets extra bytes of room.
func (k *Keeper) guard(ctx context.Context, now time.Time, part, extra int64) error {
	if k.MinFree == 0 {
		return nil
	}
	disks, err := k.Disks(ctx)
	if err != nil {
		return err
	}
	var stuck error
	for _, d := range disks {
		need := d.Total/100*int64(k.MinFree)/part - d.Free
		if d.Archive > 0 || len(disks) == 1 {
			need += extra
		}
		if need <= 0 || time.Since(k.held[d.Name]) < 2*time.Minute {
			continue
		}
		parts, err := k.Parts(ctx)
		if err != nil {
			return err
		}
		victims := Victims(parts, need, d.Hot > 0, d.Archive > 0, now, k.Loc)
		if len(victims) == 0 {
			stuck = tight{d.Name, k.MinFree}
			continue
		}
		var bytes int64
		for _, p := range victims {
			if err := k.drop(ctx, p); err != nil {
				return err
			}
			bytes += p.Bytes
		}
		if after, err := k.Disks(ctx); err != nil {
			return err
		} else if i := slices.IndexFunc(after, func(x Disk) bool { return x.Name == d.Name }); i >= 0 && after[i].Free-d.Free < bytes/2 {
			if k.held == nil {
				k.held = map[string]time.Time{}
			}
			k.held[d.Name] = time.Now()
		}
		last := victims[len(victims)-1].End(k.Loc).In(k.Loc)
		log.Printf("retention: disk %s has less than %d%% free space, logs before %s were deleted early (%s)", d.Name, k.MinFree, last.Format("2006-01-02 15:04"), size(bytes))
		k.note.Lock()
		early := say.T("{0}: the disk was filling up, so logs received before {1} were deleted early ({2})", now.In(k.Loc).Format("2006-01-02 15:04"), last.Format("2006-01-02 15:04"), size(bytes))
		k.early = &early
		k.note.Unlock()
	}
	return stuck
}

// tight: a disk is nearly full and only the last day is left on it.
type tight struct {
	disk string
	free int
}

func (t tight) Error() string {
	return fmt.Sprintf("disk %s has less than %d%% free space and there is nothing old to delete", t.disk, t.free)
}

// Victims picks the oldest partitions until enough bytes are found.
func Victims(parts []Part, need int64, hot, archive bool, now time.Time, loc *time.Location) (out []Part) {
	list := slices.DeleteFunc(slices.Clone(parts), func(p Part) bool {
		return p.Archive && !archive || !p.Archive && !hot || now.Sub(p.End(loc)) < 24*time.Hour
	})
	slices.SortStableFunc(list, func(a, b Part) int { return cmp.Compare(a.End(loc).Unix(), b.End(loc).Unix()) })
	for _, p := range list {
		if need <= 0 {
			break
		}
		out = append(out, p)
		need -= p.Bytes
	}
	return out
}

func size(n int64) string {
	switch {
	case n >= 1e12:
		return fmt.Sprintf("%.1f TB", float64(n)/1e12)
	case n >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/1e6)
}
