package queue

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func chunks(t *testing.T, q *Queue) (out []string) {
	t.Helper()
	for {
		s := q.Next()
		if s == nil {
			return out
		}
		c, err := q.Load(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range c {
			out = append(out, string(p))
		}
		q.Done(s)
	}
}

func TestOrderAndCleanUp(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	q.Append([]byte("a"), 1)
	q.Append([]byte("b"), 2)
	q.Roll(time.Hour)
	if q.Next() != nil {
		t.Error("a young segment must stay open")
	}
	q.Roll(0)
	q.Append([]byte("c"), 1)
	q.Roll(0)
	if got := strings.Join(chunks(t, q), ","); got != "a,b,c" {
		t.Error(got)
	}
	if f, b, full, err := q.Stats(); f != 0 || b != 0 || full || err != nil {
		t.Error(f, b, full, err)
	}
	if l, _ := os.ReadDir(dir); len(l) != 0 {
		t.Error("files are left:", l)
	}
}

func TestAfterCrash(t *testing.T) {
	dir := t.TempDir()
	q, _ := Open(dir, 1<<20)
	q.Append([]byte("first"), 1)
	q.Roll(0)
	q.Append([]byte("second"), 1)
	q.Append(bytes.Repeat([]byte("x"), 5000), 7)
	// no Close: the program died. The end of the last file is cut, as after a power failure.
	last := filepath.Join(dir, q.cur.Token+".seg")
	st, _ := os.Stat(last)
	os.Truncate(last, st.Size()-10)

	q2, err := Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(chunks(t, q2), ","); got != "first,second" {
		t.Error(got)
	}

	// a flipped byte must be noticed
	q3, _ := Open(dir, 1<<20)
	q3.Append([]byte("good"), 1)
	q3.Append([]byte("evil"), 1)
	p := filepath.Join(dir, q3.cur.Token+".seg")
	b, _ := os.ReadFile(p)
	b[len(b)-1] ^= 1
	os.WriteFile(p, b, 0o600)
	q4, _ := Open(dir, 1<<20)
	if got := strings.Join(chunks(t, q4), ","); got != "good" {
		t.Error(got)
	}
}

func TestFullAndRetry(t *testing.T) {
	q, _ := Open(t.TempDir(), 100)
	q.Append(make([]byte, 90), 1)
	if !q.Full() {
		t.Error("must be full")
	}
	q.Roll(0)
	s := q.Next()
	if q.Next() != nil {
		t.Error("the same segment twice")
	}
	q.Retry(s)
	if q.Next() != s || s.Tries != 1 {
		t.Error("retry")
	}
	free := make(chan bool)
	go func() { free <- q.WaitRoom() }()
	select {
	case <-free:
		t.Error("must wait")
	case <-time.After(20 * time.Millisecond):
	}
	q.Done(s)
	if !<-free {
		t.Error("must go on")
	}
	q.Append(make([]byte, 200), 1)
	go func() { free <- q.WaitRoom() }()
	time.Sleep(5 * time.Millisecond)
	q.Close()
	if <-free {
		t.Error("closed")
	}
}

func TestDiskError(t *testing.T) {
	dir := t.TempDir()
	q, _ := Open(dir, 1<<20)
	os.RemoveAll(dir) // stands for a disk that refuses to write
	q.Append([]byte("kept"), 1)
	if _, _, _, err := q.Stats(); err == nil {
		t.Error("the error must be visible")
	}
	q.Roll(0)
	if got := strings.Join(chunks(t, q), ","); got != "kept" {
		t.Error("lost:", got)
	}
	os.MkdirAll(dir, 0o700)
	q.Append([]byte("later"), 1)
	if _, _, _, err := q.Stats(); err != nil {
		t.Error("the error must go away:", err)
	}
}

func TestReject(t *testing.T) {
	dir := t.TempDir()
	q, _ := Open(dir, 1<<20)
	q.Append([]byte("bad"), 1)
	q.Roll(0)
	q.Reject(q.Next())
	if l, _ := os.ReadDir(filepath.Join(dir, "rejected")); len(l) != 1 {
		t.Error("the file must be kept")
	}
	q2, _ := Open(dir, 1<<20)
	if q2.Next() != nil {
		t.Error("a rejected segment must not come back")
	}
}
