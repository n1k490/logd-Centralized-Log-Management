package store

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"
	"time"

	"logd/internal/filter"
)

// Export writes everything that a filter lets through, the oldest records first. There is no limit: it goes through the time
// piece by piece, and only one piece at a time is in memory.
type Export struct {
	DB       *DB
	F        *filter.Filter
	From, To int64             // unix ms, To is not included
	Format   string            // log, csv or json
	Prefix   bool              // log: server and application stand before every record
	Names    map[string]string // names of servers by their IP
	Loc      *time.Location
}

const (
	pieceBytes = 48 << 20 // about this much text is asked for at once
	bom        = "\ufeff" // tells Excel that the text is UTF-8
)

var facilities = strings.Fields("kern user mail daemon auth syslog lpr news uucp cron authpriv ftp ntp audit alert clock local0 local1 local2 local3 local4 local5 local6 local7")

// names of the columns in csv and json
var exported = []string{"time", "server", "ip", "application", "level", "facility", "logger", "text"}

// columns returns what is selected and the output format of ClickHouse.
func (e *Export) columns(par values) (cols []string, format string) {
	name := "toString(host)"
	if len(e.Names) > 0 {
		var ips, names []string
		for ip, n := range e.Names {
			ips, names = append(ips, ip), append(names, n)
		}
		name = "transform(toString(host), " + par.list(ips) + ", " + par.list(names) + ", toString(host))"
	}
	if e.Format == "log" {
		if e.Prefix {
			return []string{"concat(" + name + ", ' ', app, ' ', line)"}, "TabSeparatedRaw"
		}
		return []string{"line"}, "TabSeparatedRaw"
	}
	zone := par.text(e.Loc.String())
	time := "toString(toTimeZone(ts, " + zone + "))" // 2026-12-28 21:50:12.123
	safe := func(x string) string { return x }
	format = "CSV"
	if e.Format == "csv" { // a cell that begins like a formula would be run by Excel, and anybody can write into a log
		safe = func(x string) string {
			return "if(match(" + x + `, '^[=+@\\-\\t\\r]'), concat('\'', ` + x + "), " + x + ")"
		}
	} else {
		z := "formatDateTime(ts, '%z', " + zone + ")" // +0400
		time = "concat(replaceOne(" + time + ", ' ', 'T'), substring(" + z + ", 1, 3), ':', substring(" + z + ", 4, 2))"
		format = "JSONEachRow"
	}
	return []string{time, name, "toString(host)", safe("toString(app)"), "toString(level)", "['" + strings.Join(facilities, "', '") + "'][facility + 1]", safe("toString(logger)"), safe("line")}, format
}

// piece starts reading one piece of time.
func (e *Export) piece(ctx context.Context, from, to int64) (io.ReadCloser, error) {
	var r io.ReadCloser
	err := e.DB.steady(ctx, func() error {
		if r != nil {
			r.Close()
			r = nil
		}
		tables, err := e.DB.tables(ctx, from, to)
		if err != nil || len(tables) == 0 {
			return err
		}
		par := values{}
		cols, format := e.columns(par)
		inner, outer := "SELECT ts AS at, id AS nr", []string{}
		for i, x := range cols {
			inner += fmt.Sprintf(", %s AS c%d", x, i)
			outer = append(outer, fmt.Sprintf("c%d AS %s", i, exported[i]))
		}
		var all []string
		for _, t := range tables {
			all = append(all, inner+" FROM "+t.name+" WHERE "+between(from, to)+e.DB.cond(ctx, par, t).where(e.F))
		}
		sql := "SELECT " + strings.Join(outer, ", ") + " FROM (" + strings.Join(all, " UNION ALL ") + ") ORDER BY at, nr"
		set := e.DB.searching()
		set["default_format"] = format
		set["wait_end_of_query"], set["buffer_size"] = "1", strconv.Itoa(2*pieceBytes) // a piece comes completely or not at all
		set["max_threads"] = strconv.Itoa(max(1, runtime.NumCPU()/2))
		set["output_format_json_escape_forward_slashes"], set["output_format_json_validate_utf8"] = "0", "1"
		set["max_bytes_before_external_sort"] = strconv.Itoa(1 << 30)
		params(set, par)
		r, err = e.DB.do(ctx, sql, nil, 0, set)
		return err
	})
	return r, err
}

type result struct {
	leg
	r   io.ReadCloser
	err error
}

// Run writes the file.
func (e *Export) Run(ctx context.Context, w io.Writer) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	way := Search{DB: e.DB, F: e.F, From: e.From, To: e.To, Old: true}
	l, err := way.pieces(ctx)
	if err != nil {
		return err
	}
	if e.Format == "csv" {
		if _, err := io.WriteString(w, bom+strings.Join(exported, ",")+"\n"); err != nil {
			return err
		}
	}
	want := int64(firstLook / 8)
	get := func(at int64) chan result { // the next piece is prepared while this one is being sent
		c, g := make(chan result, 1), way.next(l, at, want, 0)
		go func() {
			r := result{leg: g}
			if g.n > 0 {
				r.r, r.err = e.piece(ctx, g.lo, g.hi)
			}
			c <- r
		}()
		return c
	}
	for next := get(e.From); next != nil; {
		p := <-next
		if p.err != nil {
			return p.err
		}
		if next = nil; p.To < e.To {
			next = get(p.To)
		}
		if p.r == nil {
			continue
		}
		n, err := io.Copy(w, p.r)
		p.r.Close()
		if err != nil {
			if cancel(); next != nil {
				if x := <-next; x.r != nil {
					x.r.Close()
				}
			}
			return err
		}
		want = max(1000, int64(float64(p.n)*min(8, max(0.1, pieceBytes/float64(max(n, 1))))))
	}
	return nil
}
