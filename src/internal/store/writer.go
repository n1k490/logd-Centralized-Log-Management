package store

import (
	"context"
	"errors"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"logd/internal/event"
	"logd/internal/queue"
	"logd/internal/say"
)

const (
	flushEvery = 250 * time.Millisecond // at most this much is lost if the program is killed
	insertAge  = 2 * time.Second        // how often a new piece goes to the database
	restAge    = 30 * time.Second       // the same while the database does not answer
	blockSize  = 8 << 20
	blockLimit = 64 << 20
)

// State of the database for the status page.
type State struct {
	OK      bool // new logs are accepted
	Alive   bool // at least it answers, so old logs can be read
	Error   say.Text
	Version string
}

// Writer moves events from memory to the disk queue and from there to ClickHouse.
type Writer struct {
	DB    *DB
	Q     *queue.Queue
	Place func(*event.Event) Place
	Look  func() // asks the keeper to look at the disks: no space is left, or there is some again

	Stored atomic.Int64 // events that the database has confirmed since the start

	mu    sync.Mutex
	less  *sync.Cond // the block in memory has become smaller
	block *TextBlock
	kick  chan struct{}
	work  chan struct{}
	pool  sync.Pool
	state atomic.Pointer[State]
	ready atomic.Bool // the tables are there
	setup sync.Mutex
	wg    sync.WaitGroup
	stop  context.CancelFunc
	ctx   context.Context
}

func (w *Writer) Start() {
	w.less = sync.NewCond(&w.mu)
	w.block = &TextBlock{}
	w.pool.New = func() any { return &TextBlock{} }
	w.kick, w.work = make(chan struct{}, 1), make(chan struct{}, 1)
	w.state.Store(&State{Error: say.T("connecting")})
	w.ctx, w.stop = context.WithCancel(context.Background())
	w.wg.Add(1)
	go w.flushLoop()
	for range max(1, min(4, runtime.NumCPU()/2)) {
		w.wg.Add(1)
		go w.insertLoop()
	}
}

func (w *Writer) State() State { return *w.state.Load() }

// Take accepts events. With wait it blocks while the queue is full, without it returns false.
func (w *Writer) Take(evs []*event.Event, wait bool) bool {
	if w.Q.Full() {
		if !wait || !w.Q.WaitRoom() {
			return false
		}
	}
	b := w.pool.Get().(*TextBlock)
	for _, e := range evs {
		b.Add(e, w.Place(e))
	}
	w.mu.Lock()
	for wait && w.block.Size() > blockLimit && w.ctx.Err() == nil {
		w.less.Wait()
	}
	w.block.Merge(b)
	big := w.block.Size() > blockSize
	w.mu.Unlock()
	if b.Size() < 4<<20 {
		b.Reset()
		w.pool.Put(b)
	}
	if big {
		signal(w.kick)
	}
	return true
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (w *Writer) flush() {
	w.mu.Lock()
	b := w.block
	if b.Rows() == 0 {
		w.mu.Unlock()
		return
	}
	w.block = &TextBlock{}
	w.less.Broadcast()
	w.mu.Unlock()
	w.Q.Append(b.Native(), b.Rows())
}

func (w *Writer) flushLoop() {
	defer w.wg.Done()
	t := time.NewTicker(flushEvery)
	defer t.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-t.C:
		case <-w.kick:
		}
		w.flush()
		age := insertAge
		if !w.State().OK {
			age = restAge
		}
		w.Q.Roll(age)
		signal(w.work)
	}
}

func (w *Writer) insertLoop() {
	defer w.wg.Done()
	pause := time.Second
	last := time.Time{}
	for w.ctx.Err() == nil {
		s := w.Q.Next()
		if s == nil {
			if time.Since(last) > 10*time.Second { // nothing to write, but the status page wants to know
				last = time.Now()
				w.check()
			}
			select {
			case <-w.ctx.Done():
			case <-w.work:
			case <-time.After(time.Second):
			}
			continue
		}
		err := w.prepare()
		if err == nil {
			err = w.insert(s)
			last = time.Now()
		} else {
			w.Q.Retry(s)
		}
		if err == nil {
			pause = time.Second
			signal(w.work) // another worker may help while there is more
			continue
		}
		if w.ctx.Err() != nil {
			return
		}
		w.down(err)
		select {
		case <-w.ctx.Done():
		case <-time.After(pause):
		}
		pause = min(pause*2, 10*time.Second)
	}
}

func (w *Writer) insert(s *queue.Segment) error {
	blocks, err := w.Q.Load(s)
	if err != nil {
		log.Printf("queue: %v", err)
		w.Q.Reject(s)
		return nil
	}
	if len(blocks) == 0 {
		w.Q.Done(s)
		return nil
	}
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Minute)
	defer cancel()
	err = w.DB.Insert(ctx, s.Token, blocks)
	switch {
	case err == nil:
		w.Q.Done(s)
		w.Stored.Add(s.Rows)
		w.up()
		return nil
	case Hopeless(err):
		log.Printf("database: refuses %d records for good: %v", s.Rows, err)
		w.Q.Reject(s)
		return nil
	}
	var e *Error
	if errors.As(err, &e) && (e.Code == 60 || e.Code == 81) { // the table or the database has disappeared
		w.ready.Store(false)
	}
	if noSpace(err) {
		w.Look()
	}
	w.Q.Retry(s)
	return err
}

// prepare creates the tables once. The program also starts without a database and does this later.
func (w *Writer) prepare() error {
	if w.ready.Load() {
		return nil
	}
	w.setup.Lock()
	defer w.setup.Unlock()
	if w.ready.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(w.ctx, 2*time.Hour) // after an update the stored logs are counted once
	defer cancel()
	slow := time.AfterFunc(3*time.Second, func() { w.set(State{Alive: true, Error: preparing, Version: w.State().Version}) })
	defer slow.Stop()
	if err := w.DB.Setup(ctx); err != nil {
		return err
	}
	w.ready.Store(true)
	return nil
}

// Ready tells whether the tables can be read.
func (w *Writer) Ready() bool { return w.ready.Load() && w.State().Alive }

// Awake is like Ready, but if the database was off it looks again at once. Nobody should wait for the next regular look.
func (w *Writer) Awake() bool {
	if !w.Ready() && w.ready.Load() {
		w.check()
	}
	return w.Ready()
}

func (w *Writer) check() {
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	v, err := w.DB.Version(ctx)
	if err == nil {
		err = w.prepare()
	}
	if err != nil {
		if w.ctx.Err() == nil {
			w.down(err)
		}
		return
	}
	w.set(State{OK: true, Alive: true, Version: v})
}

func (w *Writer) up() {
	if s := w.State(); !s.OK || s.Version == "" {
		w.check()
	}
}

var (
	noRoom    = say.T("no space is left on the disk")
	preparing = say.T("the tables are being prepared after the update")
)

func (w *Writer) down(err error) {
	s := State{Error: say.From(err), Alive: answered(err), Version: w.State().Version}
	if noSpace(err) {
		s.Error = noRoom
	}
	if s.Error.F != w.State().Error.F {
		log.Printf("database: %v; new logs wait on disk", err)
	}
	w.set(s)
}

func (w *Writer) set(s State) {
	old := w.state.Swap(&s)
	if s.OK && !old.OK {
		log.Printf("database: ClickHouse %s is ready", s.Version)
		if old.Error.F == noRoom.F {
			w.Look()
		}
	}
}

// Close writes everything that is still in memory to the disk queue.
func (w *Writer) Close() {
	w.stop()
	w.mu.Lock()
	w.less.Broadcast()
	w.mu.Unlock()
	w.wg.Wait()
	w.flush()
	w.Q.Close()
}
