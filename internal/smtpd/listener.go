// Package smtpd holds the SMTP server plumbing around go-smtp.
package smtpd

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	refuseTooMany  = "421 4.7.0 Too many connections\r\n"
	refuseDenied   = "554 5.7.1 Access denied\r\n"
	refuseShutdown = "421 4.3.2 Service shutting down\r\n"

	refuseWriteTimeout = 2 * time.Second
)

// Tracker tracks open connections on the listeners it wraps. It enforces the
// session limit and the client IP allowlist at connect time and can close
// every tracked connection on shutdown.
type Tracker struct {
	max     int
	allowed []netip.Prefix
	onOpen  func()
	onClose func()

	mu     sync.Mutex
	conns  map[*trackedConn]struct{}
	closed bool // set by CloseAll
}

// NewTracker returns a Tracker. maxSessions <= 0 means no session limit; an
// empty allowlist allows every client. onOpen and onClose may be nil; they
// are called once per accepted connection and never for refused ones, and
// onOpen always before onClose. onOpen runs under the tracker's lock and
// must not call back into the Tracker.
func NewTracker(maxSessions int, allowed []netip.Prefix, onOpen, onClose func()) *Tracker {
	return &Tracker{
		max:     maxSessions,
		allowed: allowed,
		onOpen:  onOpen,
		onClose: onClose,
		conns:   make(map[*trackedConn]struct{}),
	}
}

// Open returns the number of currently tracked connections.
func (t *Tracker) Open() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.conns)
}

// CloseAll closes every tracked connection. From then on the tracker refuses
// new connections, including one whose Accept was in flight.
func (t *Tracker) CloseAll() {
	t.mu.Lock()
	t.closed = true
	conns := make([]*trackedConn, 0, len(t.conns))
	for c := range t.conns {
		conns = append(conns, c)
	}
	t.mu.Unlock()
	// Close outside the lock: it re-enters the tracker.
	for _, c := range conns {
		_ = c.Close()
	}
}

// Wrap returns a listener whose Accept never returns a refused connection.
// With replyOnRefuse the refusal line is written before the connection is
// closed (submission and plain listeners); without it the connection is
// closed silently (a listener that is wrapped by tls.NewListener, where a
// clear-text reply cannot be read).
func (t *Tracker) Wrap(l net.Listener, replyOnRefuse bool) net.Listener {
	return &trackingListener{Listener: l, t: t, reply: replyOnRefuse}
}

type trackingListener struct {
	net.Listener
	t     *Tracker
	reply bool
}

func (l *trackingListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		tc, refusal := l.t.admit(c)
		if tc != nil {
			return tc, nil
		}
		// Refuse off the accept path: a client that never reads must not
		// delay the next accept by the write deadline.
		go refuse(c, refusal, l.reply)
	}
}

// admit either registers c and returns its tracked wrapper, or returns the
// refusal line. The allowlist is checked before the session limit. After
// CloseAll every connection is refused.
func (t *Tracker) admit(c net.Conn) (*trackedConn, string) {
	if !t.isAllowed(c.RemoteAddr()) {
		return nil, refuseDenied
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, refuseShutdown
	}
	if t.max > 0 && len(t.conns) >= t.max {
		return nil, refuseTooMany
	}
	tc := &trackedConn{Conn: c, t: t}
	t.conns[tc] = struct{}{}
	// Under the lock, so a concurrent CloseAll cannot close the connection
	// (and call onClose) before onOpen has run.
	if t.onOpen != nil {
		t.onOpen()
	}
	return tc, ""
}

func (t *Tracker) isAllowed(addr net.Addr) bool {
	if len(t.allowed) == 0 {
		return true
	}
	ip, ok := addrOf(addr)
	if !ok {
		return false
	}
	for _, p := range t.allowed {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func addrOf(a net.Addr) (netip.Addr, bool) {
	if ta, ok := a.(*net.TCPAddr); ok {
		ip, ok := netip.AddrFromSlice(ta.IP)
		return ip.Unmap().WithZone(""), ok
	}
	if a == nil {
		return netip.Addr{}, false
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap().WithZone(""), true
}

func refuse(c net.Conn, line string, reply bool) {
	if reply {
		_ = c.SetWriteDeadline(time.Now().Add(refuseWriteTimeout))
		_, _ = c.Write([]byte(line))
	}
	_ = c.Close()
}

// trackedConn removes itself from the tracker and calls onClose exactly once
// on Close.
type trackedConn struct {
	net.Conn
	t    *Tracker
	once sync.Once
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		c.t.mu.Lock()
		delete(c.t.conns, c)
		c.t.mu.Unlock()
		if c.t.onClose != nil {
			c.t.onClose()
		}
	})
	return err
}
