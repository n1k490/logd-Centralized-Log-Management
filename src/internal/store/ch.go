// Package store talks to ClickHouse: it creates the tables, writes the events and applies the retention rules.
package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// DB is a ClickHouse server reached over HTTP.
type DB struct {
	URL, User, Pass string
	Name            string  // database
	ArchiveStorage  string  // storage policy of the archive table
	Reserve         float64 // share of the disk that inserts must leave free, so that old logs can still be deleted

	hc *http.Client
	spanCache
	layout atomic.Pointer[layout] // nil: the tables are not ready yet
	gentle string                 // the table that is getting new indexes with few processors
}

func NewDB(addr, user, pass, name, archiveStorage string) *DB {
	return &DB{URL: addr, User: user, Pass: pass, Name: name, ArchiveStorage: archiveStorage, hc: &http.Client{Transport: &http.Transport{
		Proxy:               nil, // the database is close, a proxy from the environment would only break it
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     8 * time.Second, // ClickHouse closes idle connections after 10 seconds
		DisableCompression:  true,
	}}}
}

// Error is an answer of ClickHouse that is not a success.
type Error struct {
	Code int // ClickHouse error code, 0 if unknown
	Text string
}

func (e *Error) Error() string { return e.Text }

func (d *DB) do(ctx context.Context, sql string, body io.Reader, size int64, set map[string]string) (io.ReadCloser, error) {
	q := url.Values{}
	for k, v := range set {
		q.Set(k, v)
	}
	if body != nil {
		q.Set("query", sql)
	} else {
		body, size = strings.NewReader(sql), int64(len(sql))
	}
	req, err := http.NewRequestWithContext(ctx, "POST", d.URL+"/?"+q.Encode(), body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	req.Header.Set("X-ClickHouse-User", d.User)
	if d.Pass != "" {
		req.Header.Set("X-ClickHouse-Key", d.Pass)
	}
	r, err := d.hc.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) { // without the long address
			err = u.Err
		}
		return nil, err
	}
	if r.StatusCode != http.StatusOK || r.Header.Get("X-ClickHouse-Exception-Code") != "" {
		defer r.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(r.Body, 4000))
		code, _ := strconv.Atoi(r.Header.Get("X-ClickHouse-Exception-Code"))
		text := strings.TrimSpace(string(b))
		if i := strings.Index(text, " (version "); i > 0 {
			text = text[:i]
		}
		if text == "" {
			text = "HTTP " + r.Status
		}
		return nil, &Error{code, text}
	}
	return r.Body, nil
}

// Values of parameters travel in the escaped form of TSV. Lists do not, their texts are in quotes already, see values.array.
var escaper = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`, "\x00", `\0`)

func params(set, par map[string]string) {
	for k, v := range par {
		if !strings.HasPrefix(k, listName) {
			v = escaper.Replace(v)
		}
		set["param_"+k] = v
	}
}

// Exec runs a statement without a result.
func (d *DB) Exec(ctx context.Context, sql string, set map[string]string) error {
	r, err := d.do(ctx, sql, nil, 0, set)
	if err != nil {
		return err
	}
	defer r.Close()
	_, err = io.Copy(io.Discard, r)
	return err
}

// Rows runs a query and returns the result as text cells. Values for {name:Type} go into par.
func (d *DB) Rows(ctx context.Context, sql string, par map[string]string) ([][]string, error) {
	set := map[string]string{"default_format": "TabSeparatedRaw", "wait_end_of_query": "1"}
	params(set, par)
	r, err := d.do(ctx, sql, nil, 0, set)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if l != "" {
			out = append(out, strings.Split(l, "\t"))
		}
	}
	return out, nil
}

// read runs a query and returns the whole answer.
func (d *DB) read(ctx context.Context, sql string, par, set map[string]string) ([]byte, error) {
	params(set, par)
	r, err := d.do(ctx, sql, nil, 0, set)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// Insert sends Native blocks. The token makes a repeated insert harmless.
func (d *DB) Insert(ctx context.Context, token string, blocks [][]byte) error {
	var size int64
	rs := make([]io.Reader, len(blocks))
	for i, b := range blocks {
		size += int64(len(b))
		rs[i] = bytes.NewReader(b)
	}
	r, err := d.do(ctx, "INSERT INTO "+d.Name+".logs FORMAT Native", io.MultiReader(rs...), size, map[string]string{
		"async_insert": "0", "insert_deduplicate": "1", "insert_deduplication_token": token, "deduplicate_blocks_in_dependent_materialized_views": "1", "wait_end_of_query": "1",
		"max_partitions_per_insert_block": "0", "max_insert_block_size": "1048576", "min_free_disk_ratio_to_perform_insert": ratio(d.Reserve),
	})
	if err != nil {
		return err
	}
	defer r.Close()
	_, err = io.Copy(io.Discard, r)
	return err
}

func ratio(f float64) string { return strconv.FormatFloat(f, 'f', 4, 64) }

// answered tells whether the error is an answer of ClickHouse, so it is running.
func answered(err error) bool {
	var e *Error
	return errors.As(err, &e)
}

// Lost tells whether the connection failed: ClickHouse is off or was just stopped.
func Lost(err error) bool {
	var n net.Error
	return !answered(err) && (errors.As(err, &n) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) && !errors.Is(err, context.DeadlineExceeded)
}

// noSpace tells whether ClickHouse refused to write because the disk is nearly full.
func noSpace(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == 243
}

// Hopeless tells whether an insert failed because of the data itself, so that trying again cannot help.
func Hopeless(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code {
	case 6, 26, 27, 32, 33, 38, 41, 53, 69, 70, 117, 131, 691: // cannot parse, wrong type, too large ...
		return true
	}
	return false
}

// Version also serves as a check that the server answers and accepts the password.
func (d *DB) Version(ctx context.Context) (string, error) {
	r, err := d.Rows(ctx, "SELECT version()", nil)
	if err != nil {
		return "", err
	}
	if len(r) != 1 {
		return "", fmt.Errorf("unexpected answer from %s, is it ClickHouse?", d.URL)
	}
	return r[0][0], nil
}

// Check tests whether the user of the database may do what logd needs. It changes nothing in the tables.
func (d *DB) Check(ctx context.Context) error {
	if err := d.Exec(ctx, "CREATE DATABASE IF NOT EXISTS "+d.Name, nil); err != nil {
		return err
	}
	for _, right := range []string{"SELECT", "INSERT", "ALTER", "CREATE TABLE", "CREATE VIEW", "DROP TABLE"} {
		r, err := d.Rows(ctx, "CHECK GRANT "+right+" ON "+d.Name+".*", nil)
		if err != nil {
			return err
		}
		if len(r) != 1 || r[0][0] != "1" {
			return fmt.Errorf("the user %s has no right for %s in the database %s", d.User, right, d.Name)
		}
	}
	return nil
}
