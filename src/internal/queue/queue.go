// Package queue keeps blocks of events on disk until the database has them.
//
// A file ("segment") holds a few seconds of logs as a list of chunks. Every chunk is written and synced
// before it counts, and it has a checksum, so after a crash everything up to the last complete chunk is there.
package queue

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	magic    = 0x3144474c // "LGD1"
	header   = 16
	memLimit = 256 << 20 // data that is kept in memory too, so that it need not be read again
	SegBytes = 64 << 20  // a segment is closed at this size
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Segment is one file of the queue.
type Segment struct {
	Token string // unique for ever: the database uses it to recognise a segment that it already has
	Rows  int64
	Bytes int64
	Tries int

	path string
	file *os.File
	mem  [][]byte
	lost int64 // records that are not in the file
	born time.Time
	busy bool
}

type Queue struct {
	Reserve float64 // share of the disk that must stay free; below it new logs are only kept in memory

	dir string
	max int64

	mu     sync.Mutex
	room   *sync.Cond // signals that a segment has gone
	cur    *Segment
	closed []*Segment // oldest first
	bytes  int64
	inMem  int64
	err    error // the last write error, nil when writing works
	stop   bool
	seq    int
}

// Open finds the segments that an earlier run left behind.
func Open(dir string, max int64) (*Queue, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	q := &Queue{dir: dir, max: max}
	q.room = sync.NewCond(&q.mu)
	list, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, f := range list {
		name, ok := strings.CutSuffix(f.Name(), ".seg")
		if !ok || f.IsDir() {
			continue
		}
		info, err := f.Info()
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, f.Name())
		if info.Size() == 0 {
			os.Remove(path)
			continue
		}
		q.closed = append(q.closed, &Segment{Token: name, Bytes: info.Size(), path: path})
		q.bytes += info.Size()
	}
	slices.SortFunc(q.closed, func(a, b *Segment) int { return cmp.Compare(a.Token, b.Token) })
	return q, nil
}

// Append stores one chunk. The queue keeps the slice. If the disk refuses it, the chunk stays only in memory.
func (q *Queue) Append(p []byte, rows int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.cur == nil {
		q.seq++
		now := time.Now()
		token := fmt.Sprintf("%016x-%04x", now.UnixNano(), q.seq&0xffff)
		s := &Segment{Token: token, path: filepath.Join(q.dir, token+".seg"), born: now}
		err := q.space()
		if err == nil {
			s.file, err = os.OpenFile(s.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o640)
		}
		if err == nil {
			err = syncDir(q.dir)
		}
		q.report(err)
		q.cur = s
	}
	s := q.cur
	size := int64(header + len(p))
	if s.file != nil {
		var h [header]byte
		binary.LittleEndian.PutUint32(h[0:], magic)
		binary.LittleEndian.PutUint32(h[4:], uint32(rows))
		binary.LittleEndian.PutUint32(h[8:], uint32(len(p)))
		binary.LittleEndian.PutUint32(h[12:], crc32.Checksum(p, castagnoli))
		err := q.space()
		if err == nil {
			_, err = s.file.Write(append(h[:], p...))
		}
		if err == nil {
			err = s.file.Sync()
		}
		if err != nil { // from here on this segment lives only in memory; what is in the file stays valid
			s.file.Close()
			s.file = nil
		}
		q.report(err)
	}
	if s.file == nil {
		s.lost += int64(rows)
	}
	s.mem = append(s.mem, p)
	s.Rows += int64(rows)
	s.Bytes += size
	q.bytes += size
	q.inMem += size
}

// ErrSpace means that the reserve of the disk is reached.
var ErrSpace = errors.New("the disk is nearly full")

// space checks that the reserve of the disk is not touched.
func (q *Queue) space() error {
	var st syscall.Statfs_t
	if q.Reserve > 0 && syscall.Statfs(q.dir, &st) == nil && float64(st.Bavail) < q.Reserve*float64(st.Blocks) {
		return ErrSpace
	}
	return nil
}

func (q *Queue) report(err error) {
	if err != nil && (q.err == nil || q.err.Error() != err.Error()) {
		log.Printf("queue: cannot write to disk, new logs are only in memory: %v", err)
	} else if err == nil && q.err != nil {
		log.Printf("queue: writing to disk works again")
	}
	q.err = err
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Roll closes the current segment when it is old or large enough. Closed segments can be taken with Next.
func (q *Queue) Roll(age time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := q.cur
	if s == nil || time.Since(s.born) < age && s.Bytes < SegBytes {
		return
	}
	q.cur = nil
	onDisk := s.file != nil
	if onDisk {
		s.file.Close()
		s.file = nil
	}
	if onDisk && q.inMem > memLimit { // read it from the file later
		q.inMem -= s.Bytes
		s.mem = nil
	}
	q.closed = append(q.closed, s)
}

// Next returns the oldest segment that nobody works on, or nil. Give it back with Done, Retry or Reject.
func (q *Queue) Next() *Segment {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, s := range q.closed {
		if !s.busy {
			s.busy = true
			return s
		}
	}
	return nil
}

// Load returns the chunks of a segment. A damaged end is left out, that happens when the power went while writing.
func (q *Queue) Load(s *Segment) ([][]byte, error) {
	if s.mem != nil {
		return s.mem, nil
	}
	f, err := os.Open(s.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out [][]byte
	var rows int64
	for {
		var h [header]byte
		if _, err := io.ReadFull(f, h[:]); err == io.EOF {
			break
		} else if err != nil {
			log.Printf("queue: %s ends in the middle of a chunk, %d records before it are fine", filepath.Base(s.path), rows)
			break
		}
		n := binary.LittleEndian.Uint32(h[8:])
		if binary.LittleEndian.Uint32(h[0:]) != magic || n > 1<<30 {
			log.Printf("queue: %s is damaged, %d records before the damage are fine", filepath.Base(s.path), rows)
			break
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(f, p); err != nil || crc32.Checksum(p, castagnoli) != binary.LittleEndian.Uint32(h[12:]) {
			log.Printf("queue: the last chunk of %s is not complete, %d records before it are fine", filepath.Base(s.path), rows)
			break
		}
		rows += int64(binary.LittleEndian.Uint32(h[4:]))
		out = append(out, p)
	}
	s.Rows = rows
	return out, nil
}

func (q *Queue) drop(s *Segment) {
	if i := slices.Index(q.closed, s); i >= 0 {
		q.closed = slices.Delete(q.closed, i, i+1)
	}
	q.bytes -= s.Bytes
	if s.mem != nil {
		q.inMem -= s.Bytes
		s.mem = nil
	}
	q.room.Broadcast()
}

// Done removes a segment that the database has.
func (q *Queue) Done(s *Segment) {
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("queue: %v", err)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.drop(s)
}

// Retry puts a segment back.
func (q *Queue) Retry(s *Segment) {
	q.mu.Lock()
	defer q.mu.Unlock()
	s.busy = false
	s.Tries++
}

// Reject moves a segment that the database can never accept out of the way, so that it does not block the others.
func (q *Queue) Reject(s *Segment) {
	bad := filepath.Join(q.dir, "rejected")
	err := os.MkdirAll(bad, 0o750)
	if err == nil {
		err = os.Rename(s.path, filepath.Join(bad, filepath.Base(s.path)))
	}
	log.Printf("queue: %s moved to %s (%v)", filepath.Base(s.path), bad, err)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.drop(s)
}

// Full tells whether the limit is reached.
func (q *Queue) Full() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.full()
}

func (q *Queue) full() bool { return q.bytes >= q.max || q.err != nil && q.inMem >= memLimit }

// WaitRoom blocks while the queue is full. It returns false when the queue is closed.
func (q *Queue) WaitRoom() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.full() && !q.stop {
		q.room.Wait()
	}
	return !q.stop
}

// Close wakes up everybody who waits. The files stay for the next start.
func (q *Queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stop {
		return
	}
	q.stop = true
	for _, s := range append(slices.Clone(q.closed), q.cur) {
		if s != nil && s.lost > 0 {
			log.Printf("queue: %d records were only in memory, because the disk did not take them, and are lost now", s.lost)
		}
	}
	if q.cur != nil && q.cur.file != nil {
		q.cur.file.Close()
		q.cur.file = nil
	}
	q.room.Broadcast()
}

// Stats returns how much is waiting.
func (q *Queue) Stats() (files int, bytes int64, full bool, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	files = len(q.closed)
	if q.cur != nil {
		files++
	}
	return files, q.bytes, q.full(), q.err
}
