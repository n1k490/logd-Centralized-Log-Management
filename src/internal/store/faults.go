package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"logd/internal/filter"
)

// This file reads the table of numbers for errors: how often which error came, from which application of which server.

// Quiet is something that must not be counted. Every part that is empty stands for everything.
type Quiet struct {
	Faults    []uint64
	Host, App string
}

func (c cond) quiet(list []Quiet) string {
	var everywhere []uint64
	var out []string
	numbers := func(l []uint64) string {
		s := make([]string, len(l))
		for i, n := range l {
			s[i] = strconv.FormatUint(n, 10)
		}
		return c.par.array("Array(UInt64)", s)
	}
	for _, q := range list {
		var l []string
		if q.Host != "" {
			l = append(l, "host = "+c.par.text(q.Host))
		}
		if q.App != "" {
			l = append(l, "app = "+c.par.text(q.App))
		}
		switch {
		case len(l) == 0:
			everywhere = append(everywhere, q.Faults...)
			continue
		case len(q.Faults) > 0:
			l = append(l, "fault IN "+numbers(q.Faults))
		}
		out = append(out, "NOT ("+strings.Join(l, " AND ")+")")
	}
	if len(everywhere) > 0 {
		out = append(out, "fault NOT IN "+numbers(everywhere))
	}
	return join(out)
}

func minutes(from, to int64) string { // unix ms
	return fmt.Sprintf("minute >= toDateTime(%d, 'UTC') AND minute < toDateTime(%d, 'UTC')", from/minute*minute/1000, (to+minute-1)/minute*minute/1000)
}

// FaultRow is how often one error came from one source.
type FaultRow struct {
	Fault       uint64
	Host, App   string
	N           int64
	First, Last int64 // unix ms, the minutes of the first and the last record
}

// Faults returns all errors of a time.
func (d *DB) Faults(ctx context.Context, f *filter.Filter, from, to int64, quiet []Quiet) (out []FaultRow, err error) {
	par := values{}
	c := cond{par: par}
	b, err := d.find(ctx, "SELECT toString(fault), host, app, sum(n), toUnixTimestamp(min(minute)), toUnixTimestamp(max(minute)) FROM "+d.Name+".faults WHERE "+
		minutes(from, to)+join(c.simple(f))+c.quiet(quiet)+" GROUP BY fault, host, app", par)
	if err != nil {
		return nil, err
	}
	for _, l := range lines(b) {
		var r FaultRow
		var id string
		if err := json.Unmarshal(l, &[]any{&id, &r.Host, &r.App, &r.N, &r.First, &r.Last}); err != nil {
			return nil, fmt.Errorf("unexpected answer of the database: %.100s", l)
		}
		r.Fault, _ = strconv.ParseUint(id, 10, 64)
		r.First, r.Last = r.First*1000, r.Last*1000
		out = append(out, r)
	}
	return out, nil
}

// FaultBars counts the errors of the filter in every bar of an axis: number of the error → bar → records.
func (d *DB) FaultBars(ctx context.Context, f *filter.Filter, a Axis, from, to int64, quiet []Quiet) (map[uint64]map[int]int64, error) {
	par := values{}
	c := cond{par: par}
	b, err := d.find(ctx, fmt.Sprintf("SELECT toString(fault), toUnixTimestamp(toStartOfInterval(minute, INTERVAL %d MINUTE)) AS u, sum(n) FROM %s.faults WHERE %s%s%s GROUP BY fault, u",
		max(1, min(15, a.unit/minute)), d.Name, minutes(from, to), join(c.simple(f)), c.quiet(quiet)), par)
	if err != nil {
		return nil, err
	}
	out := map[uint64]map[int]int64{}
	for _, l := range lines(b) {
		var id string
		var u, n int64
		if err := json.Unmarshal(l, &[]any{&id, &u, &n}); err != nil {
			return nil, fmt.Errorf("unexpected answer of the database: %.100s", l)
		}
		k, _ := strconv.ParseUint(id, 10, 64)
		if out[k] == nil {
			out[k] = map[int]int64{}
		}
		out[k][a.bar(u*1000)] += n
	}
	return out, nil
}

// ErrorWindow is the number of errors of one source in five minutes.
type ErrorWindow struct {
	Host, App string
	At        int64 // unix seconds
	N         int
}

// ErrorWindows returns all pieces of five minutes that have errors, in the order of the time. Before the moment since errors had no
// numbers yet, so there everything of the level ERROR counts.
func (d *DB) ErrorWindows(ctx context.Context, from, since time.Time, quiet []Quiet) (out []ErrorWindow, err error) {
	par := values{}
	c := cond{par: par}
	start := from
	if since.After(from) {
		start = since
	}
	sql := "SELECT minute, host, app, n FROM " + d.Name + ".faults WHERE minute >= toDateTime(" + strconv.FormatInt(start.Unix(), 10) + ", 'UTC')" + c.quiet(quiet)
	if since.After(from) {
		sql += fmt.Sprintf(" UNION ALL SELECT minute, host, app, n FROM %s.counts WHERE minute >= toDateTime(%d, 'UTC') AND minute < toDateTime(%d, 'UTC') AND level IN ('ERROR', 'FATAL')", d.Name, from.Unix(), since.Unix())
	}
	b, err := d.find(ctx, "SELECT host, app, toUnixTimestamp(toStartOfFiveMinutes(minute)) AS w, sum(n) FROM ("+sql+") GROUP BY host, app, w ORDER BY w", par)
	if err != nil {
		return nil, err
	}
	for _, l := range lines(b) {
		var w ErrorWindow
		if err := json.Unmarshal(l, &[]any{&w.Host, &w.App, &w.At, &w.N}); err != nil {
			return nil, fmt.Errorf("unexpected answer of the database: %.100s", l)
		}
		out = append(out, w)
	}
	return out, nil
}

// SourceGaps tells when a source has sent logs: an application, or the whole server if Whole is true.
type SourceGaps struct {
	Host, App string
	Whole     bool
	First     int64      // unix seconds
	Gaps      [][2]int64 // the longest times without logs: how long, and when the next log came; both in minutes
}

// Gaps returns the longest times without logs for every source.
func (d *DB) Gaps(ctx context.Context, from time.Time) (out []SourceGaps, err error) {
	b, err := d.find(ctx, fmt.Sprintf(`SELECT host, app, g, first, arraySlice(arrayReverseSort(arrayZip(arrayDifference(a), a)), 1, 8) FROM (
		SELECT host, app, grouping(app) AS g, min(m) * 60 AS first, arraySort(groupUniqArray(m)) AS a FROM (
			SELECT toString(host) AS host, toString(app) AS app, toInt64(intDiv(toUnixTimestamp(minute), 60)) AS m FROM %s.counts WHERE minute >= toDateTime(%d, 'UTC') AND minute <= now()
		) GROUP BY GROUPING SETS ((host), (host, app)))`, d.Name, from.Unix()), values{})
	if err != nil {
		return nil, err
	}
	for _, l := range lines(b) {
		var g SourceGaps
		var whole int
		if err := json.Unmarshal(l, &[]any{&g.Host, &g.App, &whole, &g.First, &g.Gaps}); err != nil {
			return nil, fmt.Errorf("unexpected answer of the database: %.100s", l)
		}
		g.Whole = whole == 1
		out = append(out, g)
	}
	return out, nil
}

// LastOf returns the newest records of an error, up to a moment.
func (d *DB) LastOf(ctx context.Context, f *filter.Filter, to int64, n int) ([][]byte, error) {
	s := Search{DB: d, F: f, From: 0, To: to}
	hot, archive, err := d.Spans(ctx)
	if err != nil {
		return nil, err
	}
	s.From = min(hot.From, to)
	if archive.To > 0 {
		s.From = min(s.From, archive.From)
	}
	l, err := s.pieces(ctx)
	if err != nil {
		return nil, err
	}
	return s.page(ctx, l, firstLook, n, "")
}
