package smtpd

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wetransform-os/smtp-bridge/internal/config"
	"github.com/wetransform-os/smtp-bridge/internal/testutil"
)

const testTimeout = 5 * time.Second

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func dial(t *testing.T, l net.Listener) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(testTimeout))
	return c
}

// acceptLoop accepts on l until it is closed and delivers each conn on the
// returned channel.
func acceptLoop(l net.Listener) <-chan net.Conn {
	ch := make(chan net.Conn, 16)
	go func() {
		defer close(ch)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			ch <- c
		}
	}()
	return ch
}

func next(t *testing.T, ch <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case c, ok := <-ch:
		if !ok {
			t.Fatal("listener closed before a connection was accepted")
		}
		return c
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for an accepted connection")
	}
	return nil
}

func expectLineThenEOF(t *testing.T, c net.Conn, want string) {
	t.Helper()
	r := bufio.NewReader(c)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read line: %v", err)
	}
	if line != want+"\r\n" {
		t.Fatalf("line = %q, want %q", line, want+"\r\n")
	}
	if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("after refusal: err = %v, want EOF", err)
	}
}

func TestSessionLimit(t *testing.T) {
	var opened, closed atomic.Int32
	tr := NewTracker(1, nil, func() { opened.Add(1) }, func() { closed.Add(1) })
	l := tr.Wrap(listen(t), true)
	ch := acceptLoop(l)

	first := dial(t, l)
	firstSrv := next(t, ch)
	if got := tr.Open(); got != 1 {
		t.Fatalf("Open() = %d, want 1", got)
	}

	second := dial(t, l)
	expectLineThenEOF(t, second, "421 4.7.0 Too many connections")
	if got := tr.Open(); got != 1 {
		t.Fatalf("Open() after refusal = %d, want 1", got)
	}
	if got := opened.Load(); got != 1 {
		t.Fatalf("onOpen calls = %d, want 1 (refused must not count)", got)
	}

	_ = first.Close()
	if err := firstSrv.Close(); err != nil {
		t.Fatal(err)
	}
	if got := tr.Open(); got != 0 {
		t.Fatalf("Open() after close = %d, want 0", got)
	}

	_ = dial(t, l)
	_ = next(t, ch)
	if got := tr.Open(); got != 1 {
		t.Fatalf("Open() = %d, want 1", got)
	}
	if got := closed.Load(); got != 1 {
		t.Fatalf("onClose calls = %d, want 1", got)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	var closed atomic.Int32
	tr := NewTracker(0, nil, nil, func() { closed.Add(1) })
	l := tr.Wrap(listen(t), true)
	ch := acceptLoop(l)

	_ = dial(t, l)
	srv := next(t, ch)
	_ = srv.Close()
	_ = srv.Close()
	if got := closed.Load(); got != 1 {
		t.Fatalf("onClose calls = %d, want exactly 1", got)
	}
	if got := tr.Open(); got != 0 {
		t.Fatalf("Open() = %d, want 0", got)
	}
}

func TestAllowlist(t *testing.T) {
	t.Run("denied", func(t *testing.T) {
		tr := NewTracker(10, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, nil, nil)
		l := tr.Wrap(listen(t), true)
		ch := acceptLoop(l)

		c := dial(t, l)
		expectLineThenEOF(t, c, "554 5.7.1 Access denied")
		select {
		case a := <-ch:
			t.Fatalf("refused connection was accepted: %v", a.RemoteAddr())
		default:
		}
		if got := tr.Open(); got != 0 {
			t.Fatalf("Open() = %d, want 0", got)
		}
	})
	t.Run("allowed", func(t *testing.T) {
		tr := NewTracker(10, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, nil, nil)
		l := tr.Wrap(listen(t), true)
		ch := acceptLoop(l)

		_ = dial(t, l)
		_ = next(t, ch)
		if got := tr.Open(); got != 1 {
			t.Fatalf("Open() = %d, want 1", got)
		}
	})
	// An IPv4-mapped entry, as loaded from the configuration, admits the
	// IPv4 client it names.
	t.Run("ipv4-mapped entry", func(t *testing.T) {
		env := map[string]string{
			"SMTP_BRIDGE_ALLOWED_CIDRS": "::ffff:127.0.0.1",
			"SMTP_BRIDGE_TLS_CERT_FILE": "/tls/tls.crt", "SMTP_BRIDGE_TLS_KEY_FILE": "/tls/tls.key",
			"SMTP_BRIDGE_HOSTNAME": "smtp.example.org",
		}
		cfg, err := config.Load(func(k string) string { return env[k] },
			func(k string) (string, bool) { v, ok := env[k]; return v, ok })
		if err != nil {
			t.Fatal(err)
		}
		tr := NewTracker(10, cfg.AllowedCIDRs, nil, nil)
		l := tr.Wrap(listen(t), true)
		ch := acceptLoop(l)

		_ = dial(t, l)
		_ = next(t, ch)
		if got := tr.Open(); got != 1 {
			t.Fatalf("Open() = %d, want 1", got)
		}
	})
}

func TestSilentRefuse(t *testing.T) {
	tr := NewTracker(10, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, nil, nil)
	l := tr.Wrap(listen(t), false)
	_ = acceptLoop(l)

	c := dial(t, l)
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(b) != 0 {
		t.Fatalf("read %q, want no bytes", b)
	}
}

func TestTLSOverTracker(t *testing.T) {
	certFile, keyFile, pool := testutil.NewCert(t)
	src, err := NewCertSource(certFile, keyFile, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: src.GetCertificate}

	tr := NewTracker(10, nil, nil, nil)
	l := tls.NewListener(tr.Wrap(listen(t), false), cfg)
	ch := acceptLoop(l)

	done := make(chan error, 1)
	go func() {
		c, err := tls.Dial("tcp", l.Addr().String(), &tls.Config{
			RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12,
		})
		if err == nil {
			_ = c.Close()
		}
		done <- err
	}()

	srv := next(t, ch)
	if _, ok := srv.(*tls.Conn); !ok {
		t.Fatalf("accepted conn is %T, want *tls.Conn", srv)
	}
	if err := srv.(*tls.Conn).Handshake(); err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("client handshake: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("client handshake timed out")
	}
	if got := tr.Open(); got != 1 {
		t.Fatalf("Open() = %d, want 1", got)
	}
	_ = srv.Close()
	if got := tr.Open(); got != 0 {
		t.Fatalf("Open() after tls.Conn.Close = %d, want 0", got)
	}
}

func TestCloseAll(t *testing.T) {
	var closed atomic.Int32
	tr := NewTracker(10, nil, nil, func() { closed.Add(1) })
	l := tr.Wrap(listen(t), true)
	ch := acceptLoop(l)

	c1 := dial(t, l)
	_ = next(t, ch)
	c2 := dial(t, l)
	_ = next(t, ch)
	if got := tr.Open(); got != 2 {
		t.Fatalf("Open() = %d, want 2", got)
	}

	tr.CloseAll()

	for i, c := range []net.Conn{c1, c2} {
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("client %d read: err = %v, want EOF", i+1, err)
		}
	}
	if got := tr.Open(); got != 0 {
		t.Fatalf("Open() = %d, want 0", got)
	}
	if got := closed.Load(); got != 2 {
		t.Fatalf("onClose calls = %d, want 2", got)
	}
}

// A connection accepted after CloseAll (an Accept in flight during shutdown)
// is closed at once and never counted.
func TestAdmitAfterCloseAll(t *testing.T) {
	var opened atomic.Int32
	tr := NewTracker(10, nil, func() { opened.Add(1) }, nil)
	l := tr.Wrap(listen(t), true)
	ch := acceptLoop(l)

	tr.CloseAll()

	c := dial(t, l)
	expectLineThenEOF(t, c, "421 4.3.2 Service shutting down")
	select {
	case a := <-ch:
		t.Fatalf("connection admitted after CloseAll: %v", a.RemoteAddr())
	default:
	}
	if got := tr.Open(); got != 0 {
		t.Fatalf("Open() = %d, want 0", got)
	}
	if got := opened.Load(); got != 0 {
		t.Fatalf("onOpen calls = %d, want 0", got)
	}
}

// onOpen runs before a concurrent CloseAll can close the connection, so
// onClose never precedes onOpen for the same connection.
func TestOnOpenBeforeOnClose(t *testing.T) {
	var (
		mu     sync.Mutex
		events []string
	)
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	tr := NewTracker(10, nil,
		func() { close(entered); <-release; record("open") },
		func() { record("close") })
	l := tr.Wrap(listen(t), true)
	_ = acceptLoop(l)

	_ = dial(t, l)
	select {
	case <-entered:
	case <-time.After(testTimeout):
		t.Fatal("onOpen not called")
	}

	closeAllDone := make(chan struct{})
	go func() {
		tr.CloseAll()
		close(closeAllDone)
	}()
	// Without the ordering guarantee CloseAll finishes while onOpen is still
	// blocked; give it a bounded chance to do so.
	select {
	case <-closeAllDone:
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-closeAllDone:
	case <-time.After(testTimeout):
		t.Fatal("CloseAll did not return")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0] != "open" || events[1] != "close" {
		t.Fatalf("events = %v, want [open close]", events)
	}
}
