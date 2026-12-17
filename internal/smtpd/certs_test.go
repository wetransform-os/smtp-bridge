package smtpd

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wetransform-os/smtp-bridge/internal/testutil"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// handshakeSerial performs a TLS handshake against src over loopback TCP and
// returns the serial of the certificate the client was served.
func handshakeSerial(t *testing.T, src *CertSource) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	srvDone := make(chan error, 1)
	go func() {
		sc, err := l.Accept()
		if err != nil {
			srvDone <- err
			return
		}
		defer func() { _ = sc.Close() }()
		_ = sc.SetDeadline(time.Now().Add(testTimeout))
		srvDone <- tls.Server(sc, &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: src.GetCertificate}).Handshake()
	}()

	cc, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	_ = cc.SetDeadline(time.Now().Add(testTimeout))
	cli := tls.Client(cc, &tls.Config{InsecureSkipVerify: true, ServerName: "localhost", MinVersion: tls.VersionTLS12}) //nolint:gosec // identity is checked by serial below
	if err := cli.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-srvDone; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	peers := cli.ConnectionState().PeerCertificates
	if len(peers) == 0 {
		t.Fatal("no peer certificate")
	}
	return peers[0].SerialNumber.String()
}

func serialOf(t *testing.T, certFile, keyFile string) string {
	t.Helper()
	kp, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(kp.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return c.SerialNumber.String()
}

// copyFile copies src over dst; both are test-controlled temp paths.
func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src) //nolint:gosec // test temp path
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil { //nolint:gosec // test temp path
		t.Fatal(err)
	}
}

// replaceWith copies the pair b over the files of pair a and sets a distinct
// modification time, so the change is visible even on coarse clocks.
func replaceWith(t *testing.T, aCert, aKey, bCert, bKey string) {
	t.Helper()
	future := time.Now().Add(time.Hour)
	for _, p := range [][2]string{{bCert, aCert}, {bKey, aKey}} {
		copyFile(t, p[0], p[1])
		if err := os.Chtimes(p[1], future, future); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNewCertSourceFailsOnBadPair(t *testing.T) {
	certFile, keyFile, _ := testutil.NewCert(t)
	if err := os.WriteFile(keyFile, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCertSource(certFile, keyFile, discardLogger()); err == nil {
		t.Fatal("NewCertSource succeeded with an unusable key")
	}
}

func TestCertReloadOnChange(t *testing.T) {
	aCert, aKey, _ := testutil.NewCert(t)
	bCert, bKey, _ := testutil.NewCert(t)
	serialA, serialB := serialOf(t, aCert, aKey), serialOf(t, bCert, bKey)
	if serialA == serialB {
		t.Fatal("test certs share a serial")
	}

	src, err := NewCertSource(aCert, aKey, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if got := handshakeSerial(t, src); got != serialA {
		t.Fatalf("serial = %s, want A (%s)", got, serialA)
	}
	if got := handshakeSerial(t, src); got != serialA {
		t.Fatalf("serial = %s, want A (%s) when unchanged", got, serialA)
	}

	replaceWith(t, aCert, aKey, bCert, bKey)
	if got := handshakeSerial(t, src); got != serialB {
		t.Fatalf("serial = %s, want B (%s) after replace", got, serialB)
	}
}

func TestCertReloadFailureKeepsOld(t *testing.T) {
	aCert, aKey, _ := testutil.NewCert(t)
	serialA := serialOf(t, aCert, aKey)

	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	src, err := NewCertSource(aCert, aKey, log)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(aKey, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(aKey, future, future); err != nil {
		t.Fatal(err)
	}

	if got := handshakeSerial(t, src); got != serialA {
		t.Fatalf("serial = %s, want old A (%s)", got, serialA)
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
		t.Fatalf("error log lines = %d, want 1; logs:\n%s", n, logs.String())
	}

	// The failed pair is not retried (and not logged again) until it changes.
	if got := handshakeSerial(t, src); got != serialA {
		t.Fatalf("serial = %s, want old A (%s)", got, serialA)
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
		t.Fatalf("error log lines after second handshake = %d, want 1", n)
	}
	if strings.Contains(logs.String(), "garbage") {
		t.Fatal("log contains key material")
	}
}

func TestCertReloadMethod(t *testing.T) {
	aCert, aKey, _ := testutil.NewCert(t)
	bCert, bKey, _ := testutil.NewCert(t)
	serialB := serialOf(t, bCert, bKey)

	src, err := NewCertSource(aCert, aKey, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	// Same mtime as before is not required: Reload always re-reads.
	copyFile(t, bCert, aCert)
	copyFile(t, bKey, aKey)
	if err := src.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := handshakeSerial(t, src); got != serialB {
		t.Fatalf("serial = %s, want B (%s)", got, serialB)
	}

	if err := os.WriteFile(aKey, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := src.Reload(); err == nil {
		t.Fatal("Reload succeeded with an unusable key")
	}
	if got := handshakeSerial(t, src); got != serialB {
		t.Fatalf("serial = %s, want old B after failed Reload", got)
	}
}
