package intake

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"logd/internal/event"
	"logd/internal/syslog"
)

const (
	batchMax = 1000 // events given to the sink at once
	maxConns = 8192
	udpIdle  = 10 * time.Minute
)

// Server receives logs. The fields must be set before Start.
type Server struct {
	Loc      *time.Location
	MaxEvent int
	Mask     bool
	AppOf    func(host string) string // application of a device that does not name itself
	// Sink takes finished events. With wait it blocks while the queue is full, otherwise it returns false and the events are lost.
	Sink func(evs []*event.Event, wait bool) bool

	Lines   atomic.Int64 // received
	Dropped atomic.Int64 // lost because the queue was full (UDP only)
	Cut     atomic.Int64 // shortened, because they were too long
	Conns   atomic.Int64 // open TCP connections

	driftMu sync.Mutex
	drifts  map[[2]string]*drift // by server and application; a new connection knows it too

	ctx     context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
	closers []func() error
	tcp     net.Addr
	udpPort int
}

func (s *Server) Start(tcp, udp string) error {
	s.ctx, s.stop = context.WithCancel(context.Background())
	if tcp != "" {
		l, err := net.Listen("tcp", tcp)
		if err != nil {
			return fmt.Errorf("listen_tcp: %w", err)
		}
		s.tcp = l.Addr()
		s.closers = append(s.closers, l.Close)
		s.wg.Add(1)
		go s.accept(l)
	}
	if udp != "" {
		if err := s.listenUDP(udp); err != nil {
			s.Stop()
			return fmt.Errorf("listen_udp: %w", err)
		}
	}
	return nil
}

// Stop takes in what has already arrived, completes all open events and returns.
func (s *Server) Stop() {
	s.stop()
	for _, c := range s.closers {
		c()
	}
	s.wg.Wait()
}

func (s *Server) driftOf(host, app string) *drift {
	s.driftMu.Lock()
	defer s.driftMu.Unlock()
	k := [2]string{host, app}
	d := s.drifts[k]
	if d == nil {
		if s.drifts == nil || len(s.drifts) >= 5*maxNames {
			s.drifts = map[[2]string]*drift{}
		}
		d = &drift{}
		s.drifts[k] = d
	}
	return d
}

func hostOf(a netip.Addr) string { return a.Unmap().WithZone("").String() }

func (s *Server) accept(l net.Listener) {
	defer s.wg.Done()
	for {
		c, err := l.Accept()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("tcp accept: %v", err) // usually too many open files
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if s.Conns.Load() >= maxConns {
			log.Printf("tcp: more than %d connections, %s refused", maxConns, c.RemoteAddr())
			c.Close()
			continue
		}
		s.Conns.Add(1)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.Conns.Add(-1)
			defer c.Close()
			s.serve(c)
		}()
	}
}

func (s *Server) serve(c net.Conn) {
	ap, err := netip.ParseAddrPort(c.RemoteAddr().String())
	if err != nil {
		return
	}
	j := newJoiner(s, hostOf(ap.Addr()))
	r := syslog.NewReader(c, max(s.MaxEvent, 64<<10))
	open := false
	var end time.Time // set when the program stops: read what is there, but not forever
	for {
		stopping := s.ctx.Err() != nil
		switch {
		case stopping:
			if end.IsZero() {
				end = time.Now().Add(3 * time.Second)
				if t, ok := c.(*net.TCPConn); ok { // tells rsyslog to stop sending; it closes its side and keeps the rest for later
					t.CloseWrite()
				}
			}
			if time.Now().After(end) {
				j.finishAll()
				s.give(j, true)
				return
			}
			c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		case open:
			c.SetReadDeadline(time.Now().Add(quiet / 3))
		default: // wake up now and then to notice the stop
			c.SetReadDeadline(time.Now().Add(time.Second))
		}
		m, err := r.Next()
		now := time.Now()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				open = j.expire(now)
				s.give(j, true)
				if !stopping {
					continue
				}
			}
			j.finishAll()
			s.give(j, true)
			s.Cut.Add(int64(r.Cut))
			return
		}
		j.add(m, now)
		for r.Buffered() && len(j.out) < batchMax {
			if m, err = r.Next(); err != nil {
				break
			}
			j.add(m, now)
		}
		open = j.expire(now)
		s.give(j, true)
	}
}

func (s *Server) give(j *joiner, wait bool) {
	if j.lines > 0 {
		s.Lines.Add(int64(j.lines))
		j.lines = 0
	}
	if len(j.out) == 0 {
		return
	}
	if !s.Sink(j.out, wait) {
		s.Dropped.Add(int64(len(j.out)))
	}
	j.out = make([]*event.Event, 0, min(batchMax, cap(j.out)))
}

/* ---------- UDP ---------- */

const soReusePort = 15 // syscall does not name it on every platform

func (s *Server) listenUDP(addr string) error {
	n := min(4, runtime.NumCPU())
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var err error
		if e := c.Control(func(fd uintptr) { err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soReusePort, 1) }); e != nil {
			return e
		}
		return err
	}}
	for i := range n {
		pc, err := lc.ListenPacket(s.ctx, "udp", addr)
		if err != nil {
			return err
		}
		u := pc.(*net.UDPConn)
		u.SetReadBuffer(64 << 20)
		if i == 0 {
			ap, _ := netip.ParseAddrPort(u.LocalAddr().String())
			s.udpPort = int(ap.Port())
			if got := readBuffer(u); got < 4<<20 {
				log.Printf("udp: the kernel gives only %d KB of buffer, short bursts may be lost; set net.core.rmem_max=67108864", got>>10)
			}
		}
		s.wg.Add(1)
		go s.serveUDP(u)
	}
	return nil
}

func readBuffer(u *net.UDPConn) (n int) {
	if rc, err := u.SyscallConn(); err == nil {
		rc.Control(func(fd uintptr) { n, _ = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF) })
	}
	return n
}

// The kernel sends all packets of one sender to the same socket, so their order is kept.
func (s *Server) serveUDP(u *net.UDPConn) {
	defer s.wg.Done()
	type peer struct {
		*joiner
		seen time.Time
	}
	peers := map[netip.AddrPort]*peer{}
	buf := make([]byte, 65536)
	var lastCheck time.Time
	check := func(now time.Time, all bool) {
		lastCheck = now
		for a, p := range peers {
			if all {
				p.finishAll()
			} else if !p.expire(now) && now.Sub(p.seen) > udpIdle {
				delete(peers, a)
			}
			s.give(p.joiner, false)
		}
	}
	defer u.Close()
	var deadline, end time.Time
	now := time.Now()
	for {
		if s.ctx.Err() != nil && end.IsZero() { // the program stops: read what is there, but not forever
			end = now.Add(time.Second)
		}
		if deadline.Sub(now) < quiet/6 {
			deadline = now.Add(quiet / 3)
			u.SetReadDeadline(deadline)
		}
		n, from, err := u.ReadFromUDPAddrPort(buf)
		now = time.Now()
		if !end.IsZero() && (err != nil || now.After(end)) {
			check(now, true)
			return
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				check(now, false)
			} else if errors.Is(err, net.ErrClosed) {
				check(now, true)
				return
			}
			continue // anything else is news about an earlier packet
		}
		p := peers[from]
		if p == nil {
			p = &peer{joiner: newJoiner(s, hostOf(from.Addr()))}
			peers[from] = p
		}
		p.seen = now
		m := buf[:n]
		for len(m) > 0 && (m[len(m)-1] == '\n' || m[len(m)-1] == '\r' || m[len(m)-1] == 0) {
			m = m[:len(m)-1]
		}
		if len(m) > 0 {
			p.add(m, now)
		}
		if len(p.out) >= batchMax {
			s.give(p.joiner, false)
		}
		if now.Sub(lastCheck) >= quiet/3 {
			check(now, false)
		}
	}
}

// KernelDrops counts the UDP packets that the kernel had to throw away, because they came faster than they were read.
func (s *Server) KernelDrops() (n int64) {
	if s.udpPort == 0 {
		return 0
	}
	want := fmt.Sprintf(":%04X", s.udpPort)
	for _, name := range []string{"/proc/net/udp", "/proc/net/udp6"} {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			w := strings.Fields(sc.Text())
			if len(w) > 12 && strings.HasSuffix(w[1], want) {
				d, _ := strconv.ParseInt(w[len(w)-1], 10, 64)
				n += d
			}
		}
		f.Close()
	}
	return n
}
