package store

import (
	"context"
	"fmt"
	"log"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"logd/internal/filter"
)

// The word index does not see the line as it is. Numbers and ids are nearly always different, so they would make the list of
// known words endless. Therefore they have an index of their own, and in the text for the first index a sign stands in their place.
// The list of real words is short. It can be read completely in a few milliseconds, and so "payment" also finds PaymentService.
//
// Package filter has the same rules in Go: filter.IDs is the same expression.
const (
	plainSQL = `lower(replaceAll(concat(head, msg), '_', ' '))`
	idSign   = "№"
)

var (
	idPattern = "'" + strings.ReplaceAll(filter.IDs, `\`, `\\`) + "'"
	namesSQL  = `replaceRegexpAll(` + plainSQL + `, ` + idPattern + `, '` + idSign + `')`
	idsSQL    = `arrayStringConcat(extractAll(` + plainSQL + `, ` + idPattern + `), ' ')`
)

type index struct{ name, sql string }

const textIndex = "TYPE text(tokenizer = 'splitByNonAlpha', posting_list_codec = 'bitpacking', dictionary_block_size = 2048)"

var (
	// the fast table: every word and every id with all its records
	hotIndexes = []index{
		{"names", namesSQL + " " + textIndex},
		{"ids", idsSQL + " " + textIndex},
	}
	// the archive: only what tells for every 8192 records whether something may be there
	archiveIndexes = []index{
		{"ids", idsSQL + " TYPE tokenbf_v1(32768, 3, 0) GRANULARITY 1"},
		{"grams", namesSQL + " TYPE ngrambf_v1(4, 8192, 3, 0) GRANULARITY 1"},
	}
	oldIndexes = []string{"words", "heads"} // until version 0.1
)

// An index of a large piece is built in several steps, so that this takes at most 256 MB.
const smallIndex = "text_index_max_memory_usage_before_flush = 268435456"

func (d *DB) logTable(name, zstd, text string, indexes []index, extra string) string {
	var x string
	for _, i := range indexes {
		x += ",\n\tINDEX " + i.name + " " + i.sql
	}
	return strings.ReplaceAll(`CREATE TABLE IF NOT EXISTS `+d.Name+`.`+name+` (
	id UInt64 CODEC(Delta(8), ZSTD(ZZ)),
	ts DateTime64(3, 'UTC') CODEC(Delta(8), ZSTD(ZZ)),
	recv DateTime64(3, 'UTC') CODEC(Delta(8), ZSTD(ZZ)),
	policy UInt16,
	part DateTime('UTC'),
	step UInt8,
	host LowCardinality(String),
	hostname LowCardinality(String),
	app LowCardinality(String),
	facility UInt8,
	level `+levelType+`,
	logger LowCardinality(String) CODEC(ZSTD(ZZ)),
	body UInt16 CODEC(ZSTD(ZZ)),
	head String CODEC(ZSTD(`+text+`)),
	msg String CODEC(ZSTD(`+text+`)),
	`+faultColumn+`,
	line String ALIAS `+lineSQL, "ZZ", zstd) + x + `
) ENGINE = MergeTree
PARTITION BY (policy, part, step)
ORDER BY (toStartOfFiveMinutes(ts), host, app, logger, ts)
SETTINGS ` + extra
}

// faultColumn says for errors which one it is. It is nearly always 0, so it takes no room.
const faultColumn = "fault UInt64 CODEC(ZSTD(1))"

// numbers is a table with the number of records of every minute. The database fills it with every insert. It answers most questions
// about time without the logs themselves.
type numbers struct {
	name  string
	extra string   // columns besides minute, host and app
	key   []string // what is counted, in the order of the table
	where string
}

var (
	counts = numbers{"counts", "facility UInt8,\n\tlevel " + levelType, []string{"minute", "host", "app", "facility", "level"}, ""}
	faults = numbers{"faults", "fault UInt64 CODEC(ZSTD(1)),\n\tlevel " + levelType, []string{"minute", "fault", "host", "app", "level"}, " AND fault != 0"}
)

func (x numbers) columns() string { return "policy, part, step, " + strings.Join(x.key, ", ") }

func (d *DB) numbersTable(x numbers, name string) string {
	return `CREATE TABLE IF NOT EXISTS ` + d.Name + `.` + name + ` (
	policy UInt16,
	part DateTime('UTC'),
	step UInt8,
	minute DateTime('UTC') CODEC(Delta(4), ZSTD(1)),
	host LowCardinality(String),
	app LowCardinality(String),
	` + x.extra + `,
	n UInt64 CODEC(ZSTD(1))
) ENGINE = SummingMergeTree(n)
PARTITION BY (policy, part, step)
ORDER BY (` + strings.Join(x.key, ", ") + `)
SETTINGS non_replicated_deduplication_window = 10000, fsync_after_insert = 1, fsync_part_directory = 1`
}

func (d *DB) numbersOf(x numbers, table, where string) string {
	return "SELECT policy, part, step, toStartOfMinute(ts) AS " + strings.Join(x.key, ", ") + ", count() AS n FROM " + d.Name + "." + table + " WHERE " + where + x.where + " GROUP BY " + x.columns()
}

// countAgain counts stored logs into a new table and lets a statement take them over.
func (d *DB) countAgain(ctx context.Context, x numbers, where string, take func() string) error {
	tmp := d.Name + "." + x.name + "_new"
	drop := func() string { return "DROP TABLE IF EXISTS " + tmp + " SYNC" }
	from := func(table string) func() string {
		return func() string {
			return "INSERT INTO " + tmp + " (" + x.columns() + ", n) " + d.numbersOf(x, table, where)
		}
	}
	for _, sql := range []func() string{drop, func() string { return d.numbersTable(x, x.name+"_new") }, from("logs"), from("logs_archive"), take, drop} {
		if err := d.Exec(ctx, sql(), map[string]string{"max_partitions_per_insert_block": "0", "insert_deduplicate": "0", "wait_end_of_query": "1"}); err != nil {
			return err
		}
	}
	return nil
}

// layout tells which tables already have the indexes of this version.
type layout struct{ hot, archive bool }

// Setup creates the database and the tables, or brings the tables of an earlier version up to date. New logs are stored only after it,
// so what takes long is left to upgrade, which runs meanwhile.
func (d *DB) Setup(ctx context.Context) error {
	for _, sql := range []string{
		"CREATE DATABASE IF NOT EXISTS " + d.Name,
		d.logTable("logs", "1", "3", hotIndexes, "non_replicated_deduplication_window = 10000, fsync_after_insert = 1, fsync_part_directory = 1, "+smallIndex),
		d.logTable("logs_archive", "9", "9", archiveIndexes, d.archiveSettings()),
	} {
		if err := d.Exec(ctx, sql, nil); err != nil {
			return err
		}
	}
	older, err := d.Rows(ctx, `SELECT name FROM system.tables WHERE database = {db:String} AND name IN ('logs', 'logs_archive', 'logs_moving')
		AND name NOT IN (SELECT table FROM system.columns WHERE database = {db:String} AND name = 'fault')`, map[string]string{"db": d.Name})
	if err != nil {
		return err
	}
	for _, r := range older { // until version 0.2
		if err := d.Exec(ctx, "ALTER TABLE "+d.Name+"."+r[0]+" ADD COLUMN IF NOT EXISTS "+faultColumn+" AFTER msg", nil); err != nil {
			return err
		}
	}
	have, err := d.indexes(ctx)
	if err != nil {
		return err
	}
	for table, want := range map[string][]index{"logs": hotIndexes, "logs_archive": archiveIndexes} {
		for _, x := range want {
			if !slices.Contains(have[table], x.name) {
				if err := d.Exec(ctx, "ALTER TABLE "+d.Name+"."+table+" ADD INDEX "+x.name+" "+x.sql, nil); err != nil {
					return err
				}
			}
		}
	}
	if err := d.setupMoving(ctx, have); err != nil {
		return err
	}
	if err := d.setupCounts(ctx); err != nil {
		return err
	}
	old := func(table string) bool {
		return slices.ContainsFunc(oldIndexes, func(x string) bool { return slices.Contains(have[table], x) })
	}
	d.layout.Store(&layout{hot: !old("logs"), archive: !old("logs_archive")})
	return nil
}

func (d *DB) archiveSettings() string {
	s := "fsync_after_insert = 1, fsync_part_directory = 1" // the original is deleted right after the copy
	if d.ArchiveStorage != "" {
		s += ", storage_policy = '" + d.ArchiveStorage + "'"
	}
	return s
}

func (d *DB) indexes(ctx context.Context) (map[string][]string, error) {
	rows, err := d.Rows(ctx, "SELECT table, name FROM system.data_skipping_indices WHERE database = {db:String} ORDER BY table, name", map[string]string{"db": d.Name})
	out := map[string][]string{}
	for _, r := range rows {
		out[r[0]] = append(out[r[0]], r[1])
	}
	return out, err
}

// setupMoving creates the table where copies for the archive are made. It must be exactly like the archive.
// It never holds anything that is not also in the fast table, so it can always be thrown away.
func (d *DB) setupMoving(ctx context.Context, have map[string][]string) error {
	r, err := d.Rows(ctx, "SELECT uniqExact(storage_policy) FROM system.tables WHERE database = {db:String} AND name IN ('logs_archive', 'logs_moving')", map[string]string{"db": d.Name})
	if err != nil {
		return err
	}
	if len(have["logs_moving"]) > 0 && (!slices.Equal(have["logs_moving"], have["logs_archive"]) || r[0][0] != "1") {
		if err := d.Exec(ctx, "DROP TABLE "+d.Name+".logs_moving SYNC", map[string]string{"max_table_size_to_drop": "0"}); err != nil {
			return err
		}
	}
	return d.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+d.Name+".logs_moving AS "+d.Name+".logs_archive", nil)
}

// setupCounts creates the tables of numbers. If there are logs already, they are counted first. From then on the database does that with every insert.
func (d *DB) setupCounts(ctx context.Context) error {
	r, err := d.Rows(ctx, "SELECT count() FROM system.tables WHERE database = {db:String} AND name = 'counts'", map[string]string{"db": d.Name})
	if err != nil {
		return err
	}
	if r[0][0] == "0" {
		start := time.Now()
		if err := d.countAgain(ctx, counts, "1", func() string { return "RENAME TABLE " + d.Name + ".counts_new TO " + d.Name + ".counts" }); err != nil {
			return err
		}
		if t := time.Since(start); t > 2*time.Second {
			log.Printf("database: the stored logs were counted in %v", t.Round(100*time.Millisecond))
		}
	}
	for _, x := range []numbers{counts, faults} { // no log of an earlier version has a fault, so there is nothing to count
		for _, sql := range []string{d.numbersTable(x, x.name), "CREATE MATERIALIZED VIEW IF NOT EXISTS " + d.Name + "." + x.name + "_in TO " + d.Name + "." + x.name + " AS " + d.numbersOf(x, "logs", "1")} {
			if err := d.Exec(ctx, sql, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// upgrade gives logs of an earlier version the new indexes, in the background. Until then a search in them reads the text itself.
// It is called again and again until done is 1. That number tells how many of the records have them.
func (d *DB) upgrade(ctx context.Context) (done float64, err error) {
	l := d.layout.Load()
	if l == nil || l.hot && l.archive {
		return 1, nil
	}
	rows, err := d.Rows(ctx, `SELECT table, count(), sum(rows) FROM system.parts WHERE active AND database = {db:String} AND table IN ('logs', 'logs_archive') GROUP BY table`, map[string]string{"db": d.Name})
	if err != nil {
		return 0, err
	}
	parts, records, all := map[string]float64{}, map[string]float64{}, 0.0
	for _, r := range rows {
		parts[r[0]], _ = strconv.ParseFloat(r[1], 64)
		records[r[0]], _ = strconv.ParseFloat(r[2], 64)
		all += records[r[0]]
	}
	next, left := *l, 0.0 // records without the indexes
	for _, t := range []struct {
		table   string
		indexes []index
		ready   *bool
	}{{"logs", hotIndexes, &next.hot}, {"logs_archive", archiveIndexes, &next.archive}} {
		if *t.ready {
			continue
		}
		if left > 0 { // one after the other
			left += records[t.table]
			continue
		}
		share, e := d.reindex(ctx, t.table, t.indexes, parts[t.table])
		if err = e; share > 0 || err != nil {
			left += max(1, share*records[t.table])
			continue
		}
		*t.ready = true
		now := next
		d.layout.Store(&now)
		log.Printf("database: %s has its new indexes", t.table)
	}
	return max(0, 1-left/max(1, all)), err
}

// reindex looks after one table. It returns the share of the table that does not have the new indexes yet.
func (d *DB) reindex(ctx context.Context, table string, indexes []index, parts float64) (left float64, err error) {
	name := d.Name + "." + table
	r, err := d.Rows(ctx, `SELECT countIf(NOT is_done), sum(parts_to_do), count(), anyIf(latest_fail_reason, NOT is_done) FROM system.mutations WHERE database = {db:String} AND table = {t:String} AND command LIKE '%MATERIALIZE INDEX%'`,
		map[string]string{"db": d.Name, "t": table})
	if err != nil {
		return 1, err
	}
	begun, busy := r[0][2] != "0", r[0][0] != "0"
	if busy || !begun {
		if err := d.gently(ctx, table); err != nil {
			return 1, err
		}
	}
	if !begun {
		var l []string
		for _, x := range indexes {
			l = append(l, "MATERIALIZE INDEX "+x.name)
		}
		log.Printf("database: %s gets new indexes for faster search; this runs in the background", table)
		return 1, d.Exec(ctx, "ALTER TABLE "+name+" "+strings.Join(l, ", "), map[string]string{"mutations_sync": "0"})
	}
	if busy {
		if len(r[0]) > 3 && r[0][3] != "" { // ClickHouse tries again by itself
			err = fmt.Errorf("%s: %.300s", table, r[0][3])
		}
		n, _ := strconv.ParseFloat(r[0][1], 64)
		return min(1, max(0.001, n/2/max(1, parts))), err // every index is a work of its own
	}
	var drop []string
	for _, x := range oldIndexes {
		drop = append(drop, "DROP INDEX IF EXISTS "+x)
	}
	if err := d.Exec(ctx, "ALTER TABLE "+name+" RESET SETTING "+taskSetting, nil); err != nil {
		return 1, err
	}
	if err := d.Exec(ctx, "ALTER TABLE "+name+" "+strings.Join(drop, ", "), map[string]string{"mutations_sync": "1"}); err != nil {
		return 1, err
	}
	if table == "logs_archive" {
		have, err := d.indexes(ctx)
		if err == nil {
			err = d.setupMoving(ctx, have)
		}
		if err != nil {
			return 1, err
		}
	}
	return 0, nil
}

const taskSetting = "number_of_free_entries_in_pool_to_execute_mutation"

// gently limits how much of the server the new indexes may take: a quarter of the processors. Without it ClickHouse would
// work on a dozen pieces at once, which is too much for a small server.
func (d *DB) gently(ctx context.Context, table string) error {
	if d.gentle == table {
		return nil
	}
	r, err := d.Rows(ctx, `SELECT toUInt32(arrayProduct(groupArray(toFloat64(value)))) FROM system.server_settings WHERE name IN ('background_pool_size', 'background_merges_mutations_concurrency_ratio')`, nil)
	if err != nil {
		return err
	}
	all, _ := strconv.Atoi(r[0][0])
	if all < 2 {
		return nil
	}
	free := max(1, all+1-max(1, runtime.NumCPU()/4))
	set := fmt.Sprintf("%s = %d", taskSetting, free)
	if table == "logs" {
		set += ", " + smallIndex
	}
	if err := d.Exec(ctx, "ALTER TABLE "+d.Name+"."+table+" MODIFY SETTING "+set, nil); err != nil {
		return err
	}
	d.gentle = table
	return nil
}

// upgrading tells that nothing can be moved to the archive yet.
func (d *DB) upgrading() bool {
	l := d.layout.Load()
	return l == nil || !l.archive
}
