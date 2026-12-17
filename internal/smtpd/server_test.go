package smtpd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
	"github.com/wetransform-os/smtp-bridge/internal/observability"
	"github.com/wetransform-os/smtp-bridge/internal/testutil"
)

const testMsg = "From: Sender <sender@example.org>\r\n" +
	"To: rcpt1@example.com\r\n" +
	"Subject: Hello\r\n" +
	"\r\n" +
	"Hello world\r\n"

type harness struct {
	srv    *Server
	be     *fakeBackend
	logs   *syncBuffer
	reg    *prometheus.Registry
	health *observability.Health
	pool   *x509.CertPool

	sub, tls, plain string
}

type setup struct {
	cfg      *config.Config
	be       *fakeBackend
	slotWait time.Duration // 0 keeps the default
	hook     func()        // Server.dataReturnHook
}

func start(t *testing.T, mod func(*setup)) *harness {
	t.Helper()
	certFile, keyFile, pool := testutil.NewCert(t)
	s := &setup{
		cfg: &config.Config{
			Backend:               "fake",
			ListenSubmission:      "127.0.0.1:0",
			ListenTLS:             "127.0.0.1:0",
			ListenPlain:           "127.0.0.1:0",
			TLSCertFile:           certFile,
			TLSKeyFile:            keyFile,
			Hostname:              "localhost",
			MaxSessions:           100,
			MaxConcurrentMessages: 8,
			ShutdownGrace:         5 * time.Second,
		},
		be: newFakeBackend(),
	}
	if mod != nil {
		mod(s)
	}
	logs := &syncBuffer{}
	reg := prometheus.NewRegistry()
	h := &harness{
		be:     s.be,
		logs:   logs,
		reg:    reg,
		health: &observability.Health{},
		pool:   pool,
	}
	srv, err := New(s.cfg, s.be, observability.NewLogger(logs, slog.LevelDebug), observability.NewMetrics(reg), h.health)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.slotWait != 0 {
		srv.slotWait = s.slotWait
	}
	srv.dataReturnHook = s.hook
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	h.srv = srv
	sub, tlsAddr, plain := srv.Addrs()
	if sub != nil {
		h.sub = sub.String()
	}
	if tlsAddr != nil {
		h.tls = tlsAddr.String()
	}
	if plain != nil {
		h.plain = plain.String()
	}
	return h
}

func (h *harness) clientTLS() *tls.Config {
	return &tls.Config{RootCAs: h.pool, ServerName: "localhost", MinVersion: tls.VersionTLS12}
}

func (h *harness) dialSubmission(t *testing.T) *smtp.Client {
	t.Helper()
	c, err := smtp.DialStartTLS(h.sub, h.clientTLS())
	if err != nil {
		t.Fatalf("dial submission: %v", err)
	}
	return withDeadline(t, c)
}

func (h *harness) dialImplicit(t *testing.T) *smtp.Client {
	t.Helper()
	c, err := smtp.DialTLS(h.tls, h.clientTLS())
	if err != nil {
		t.Fatalf("dial implicit TLS: %v", err)
	}
	return withDeadline(t, c)
}

func (h *harness) dialPlain(t *testing.T) *smtp.Client {
	t.Helper()
	c, err := smtp.Dial(h.plain)
	if err != nil {
		t.Fatalf("dial plain: %v", err)
	}
	return withDeadline(t, c)
}

func withDeadline(t *testing.T, c *smtp.Client) *smtp.Client {
	t.Helper()
	c.CommandTimeout = testTimeout
	c.SubmissionTimeout = testTimeout
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func authPlain(t *testing.T, c *smtp.Client) {
	t.Helper()
	if err := c.Auth(sasl.NewPlainClient("", "u", "p")); err != nil {
		t.Fatalf("AUTH PLAIN: %v", err)
	}
}

// send runs one transaction and returns the text of the final reply (with
// its enhanced code), or the error.
func send(c *smtp.Client, to []string, body string) (string, error) {
	if err := c.Mail("sender@example.org", nil); err != nil {
		return "", err
	}
	for _, r := range to {
		if err := c.Rcpt(r, nil); err != nil {
			return "", err
		}
	}
	w, err := c.Data()
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(w, body); err != nil {
		return "", err
	}
	resp, err := w.CloseWithResponse()
	if err != nil {
		return "", err
	}
	return resp.StatusText, nil
}

// wantSMTPError checks the reply code and enhanced code of err and returns
// the reply text.
func wantSMTPError(t *testing.T, err error, code int, ec smtp.EnhancedCode) string {
	t.Helper()
	var se *smtp.SMTPError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want an SMTP %d reply", err, err, code)
	}
	if se.Code != code || se.EnhancedCode != ec {
		t.Fatalf("reply = %d %v %q, want %d %v", se.Code, se.EnhancedCode, se.Message, code, ec)
	}
	return se.Message
}

// rawConn speaks SMTP line by line, for what the go-smtp client hides.
type rawConn struct {
	t  *testing.T
	c  net.Conn
	tp *textproto.Conn
}

func dialRaw(t *testing.T, addr string, tlsConfig *tls.Config) *rawConn {
	t.Helper()
	var (
		c   net.Conn
		err error
	)
	if tlsConfig != nil {
		c, err = tls.Dial("tcp", addr, tlsConfig)
	} else {
		c, err = net.Dial("tcp", addr)
	}
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(testTimeout))
	r := &rawConn{t: t, c: c, tp: textproto.NewConn(c)}
	if code, msg := r.read(); code != 220 {
		t.Fatalf("greeting = %d %s", code, msg)
	}
	return r
}

func (r *rawConn) read() (int, string) {
	r.t.Helper()
	code, msg, err := r.tp.ReadResponse(0)
	if err != nil {
		var pe textproto.ProtocolError
		if errors.As(err, &pe) {
			r.t.Fatalf("read reply: %v", err)
		}
		var te *textproto.Error
		if !errors.As(err, &te) {
			r.t.Fatalf("read reply: %v", err)
		}
	}
	return code, msg
}

func (r *rawConn) cmd(format string, args ...any) (int, string) {
	r.t.Helper()
	if err := r.tp.PrintfLine(format, args...); err != nil {
		r.t.Fatalf("write: %v", err)
	}
	return r.read()
}

func (r *rawConn) expect(want int, format string, args ...any) string {
	r.t.Helper()
	code, msg := r.cmd(format, args...)
	if code != want {
		r.t.Fatalf("%q: reply %d %s, want %d", strings.Fields(format)[0], code, msg, want)
	}
	return msg
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// logLines returns the captured JSON log lines with the given msg.
func logLines(t *testing.T, h *harness, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// metricValue returns the value of the counter or gauge with exactly these
// labels, and whether it exists.
func metricValue(t *testing.T, h *harness, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	mfs, err := h.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	metrics:
		for _, m := range mf.GetMetric() {
			if len(m.GetLabel()) != len(labels) {
				continue
			}
			for _, lp := range m.GetLabel() {
				if labels[lp.GetName()] != lp.GetValue() {
					continue metrics
				}
			}
			if m.GetCounter() != nil {
				return m.GetCounter().GetValue(), true
			}
			return m.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

// waitFor polls cond until it holds or the test timeout ends.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *harness) ready() bool {
	rec := httptest.NewRecorder()
	observability.NewHandler(h.health, h.reg).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec.Code == http.StatusOK
}

// go-smtp hands over a quoted local part unquoted (`"a b"@example.org` as
// `a b@example.org`), the same form net/mail gives for header addresses, so
// the two can be compared directly.
func TestEnvelopeQuotedLocalPartUnquoted(t *testing.T) {
	h := start(t, nil)
	c := h.dialSubmission(t)
	if err := c.Hello("client.example.org"); err != nil {
		t.Fatal(err)
	}
	authPlain(t, c)
	if _, err := send(c, []string{`"a b"@example.org`}, testMsg); err != nil {
		t.Fatalf("send: %v", err)
	}
	msgs := h.be.messages()
	if len(msgs) != 1 || !slices.Equal(msgs[0].EnvelopeTo, []string{"a b@example.org"}) {
		t.Fatalf("messages %d, EnvelopeTo %q", len(msgs), msgs[0].EnvelopeTo)
	}
}

// A recipient with a control character is refused at RCPT: formatting it for
// the provider could change it into another mailbox.
func TestRcptControlCharacterRefused(t *testing.T) {
	h := start(t, nil)
	c := h.dialSubmission(t)
	if err := c.Hello("client.example.org"); err != nil {
		t.Fatal(err)
	}
	authPlain(t, c)
	// Not valid UTF-8 either: JSON encoding would replace the byte with
	// U+FFFD and name another mailbox.
	bad := []string{
		"a\x01b@example.org", "a\x7fb@example.org", "\"a\x01b\"@example.org", "\"a\x7fb\"@example.org",
		"j\xf6rg@example.org", "\"j\xf6rg\"@example.org",
	}
	for _, opts := range []*smtp.MailOptions{nil, {UTF8: true}} {
		if err := c.Mail("sender@example.org", opts); err != nil {
			t.Fatal(err)
		}
		for _, rcpt := range bad {
			err := c.Rcpt(rcpt, nil)
			if text := wantSMTPError(t, err, 501, smtp.EnhancedCode{5, 1, 3}); text != "Bad recipient address" {
				t.Errorf("%q: reply text %q", rcpt, text)
			}
		}
		for _, rcpt := range []string{"rcpt@example.com", `"a b"@example.org`, "jörg@example.org"} {
			if err := c.Rcpt(rcpt, nil); err != nil {
				t.Errorf("%q (utf8 %v): %v", rcpt, opts != nil, err)
			}
		}
		if err := c.Reset(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSubmissionHappyPath(t *testing.T) {
	h := start(t, nil)
	if !h.ready() {
		t.Fatal("/readyz not ready after Start")
	}
	c := h.dialSubmission(t)
	if err := c.Hello("client.example.org"); err != nil {
		t.Fatal(err)
	}
	if ok, mechs := c.Extension("AUTH"); !ok || mechs != "PLAIN LOGIN" {
		t.Fatalf("AUTH extension = %v %q, want PLAIN LOGIN", ok, mechs)
	}
	authPlain(t, c)

	got, err := send(c, []string{"rcpt1@example.com", "rcpt2@example.com"}, testMsg)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if want := "2.0.0 Message accepted for delivery id=fake-1"; got != want {
		t.Fatalf("reply = %q, want %q", got, want)
	}
	if err := c.Quit(); err != nil {
		t.Fatalf("QUIT: %v", err)
	}

	msgs := h.be.messages()
	if len(msgs) != 1 {
		t.Fatalf("backend got %d messages, want 1", len(msgs))
	}
	if to := msgs[0].EnvelopeTo; len(to) != 2 || to[0] != "rcpt1@example.com" || to[1] != "rcpt2@example.com" {
		t.Fatalf("EnvelopeTo = %v", to)
	}
	if msgs[0].EnvelopeFrom != "sender@example.org" {
		t.Fatalf("EnvelopeFrom = %q", msgs[0].EnvelopeFrom)
	}
	if creds := h.be.credentials(); creds[0] == nil {
		t.Fatal("credential is nil")
	}
	waitFor(t, "session gauge back to 0", func() bool {
		v, _ := metricValue(t, h, "smtp_bridge_sessions_active", nil)
		return v == 0 && h.srv.tracker.Open() == 0
	})
}

func TestAuthLogin(t *testing.T) {
	h := start(t, nil)

	t.Run("initial response", func(t *testing.T) {
		c := h.dialSubmission(t)
		if err := c.Auth(sasl.NewLoginClient("u", "p")); err != nil {
			t.Fatalf("AUTH LOGIN: %v", err)
		}
		if _, err := send(c, []string{"rcpt1@example.com"}, testMsg); err != nil {
			t.Fatalf("send: %v", err)
		}
	})
	t.Run("prompts", func(t *testing.T) {
		r := dialRaw(t, h.tls, h.clientTLS())
		r.expect(250, "EHLO client.example.org")
		if got := r.expect(334, "AUTH LOGIN"); got != b64("Username:") {
			t.Fatalf("first prompt = %q, want %q", got, b64("Username:"))
		}
		if got := r.expect(334, "%s", b64("u")); got != b64("Password:") {
			t.Fatalf("second prompt = %q, want %q", got, b64("Password:"))
		}
		r.expect(235, "%s", b64("p"))
		r.expect(250, "MAIL FROM:<sender@example.org>")
	})
	t.Run("bad password", func(t *testing.T) {
		r := dialRaw(t, h.tls, h.clientTLS())
		r.expect(250, "EHLO client.example.org")
		r.expect(334, "AUTH LOGIN %s", b64("u"))
		if got := r.expect(535, "%s", b64("wrong")); got != "5.7.8 Authentication credentials invalid" {
			t.Fatalf("reply = %q", got)
		}
	})
}

func TestAuthBad(t *testing.T) {
	h := start(t, nil)
	c := h.dialSubmission(t)
	err := c.Auth(sasl.NewPlainClient("", "lm_testtoken-wronguser", "wrong"))
	msg := wantSMTPError(t, err, 535, smtp.EnhancedCode{5, 7, 8})
	if msg != "Authentication credentials invalid" {
		t.Fatalf("message = %q", msg)
	}

	lines := logLines(t, h, "authentication failed")
	if len(lines) != 1 {
		t.Fatalf("got %d 'authentication failed' lines, want 1:\n%s", len(lines), h.logs.String())
	}
	if lines[0]["client_ip"] != "127.0.0.1" {
		t.Fatalf("client_ip = %v", lines[0]["client_ip"])
	}
	if strings.Contains(h.logs.String(), "lm_testtoken-wronguser") || strings.Contains(h.logs.String(), "wrong\"") {
		t.Fatalf("log contains the attempted credential:\n%s", h.logs.String())
	}
}

func TestAuthBeforeTLS(t *testing.T) {
	h := start(t, nil)
	r := dialRaw(t, h.sub, nil)
	ehlo := r.expect(250, "EHLO client.example.org")
	if strings.Contains(ehlo, "AUTH") {
		t.Fatalf("EHLO before TLS offers AUTH:\n%s", ehlo)
	}
	if !strings.Contains(ehlo, "STARTTLS") {
		t.Fatalf("EHLO does not offer STARTTLS:\n%s", ehlo)
	}
	code, msg := r.cmd("AUTH PLAIN %s", b64("\x00u\x00p"))
	t.Logf("AUTH before TLS: %d %s", code, msg)
	if code/100 != 5 {
		t.Fatalf("AUTH before TLS: %d %s, want a 5xx", code, msg)
	}
}

func TestMailBeforeAuth(t *testing.T) {
	h := start(t, nil)
	c := h.dialSubmission(t)
	err := c.Mail("sender@example.org", nil)
	msg := wantSMTPError(t, err, 530, smtp.EnhancedCode{5, 7, 0})
	if msg != "Authentication required" {
		t.Fatalf("message = %q", msg)
	}
}

func TestImplicitTLS(t *testing.T) {
	h := start(t, nil)
	c := h.dialImplicit(t)
	if err := c.Hello("client.example.org"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.Extension("STARTTLS"); ok {
		t.Fatal("implicit TLS listener offers STARTTLS")
	}
	authPlain(t, c)
	got, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if !strings.HasPrefix(got, "2.0.0 Message accepted for delivery id=") {
		t.Fatalf("reply = %q", got)
	}
}

func TestPlainListener(t *testing.T) {
	h := start(t, nil)
	if len(logLines(t, h, "plain SMTP listener is on, AUTH is allowed without TLS; use it for local tests only")) != 1 {
		t.Fatalf("no warning for the plain listener:\n%s", h.logs.String())
	}
	c := h.dialPlain(t)
	authPlain(t, c)
	if _, err := send(c, []string{"rcpt1@example.com"}, testMsg); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func TestListenersOff(t *testing.T) {
	h := start(t, func(s *setup) {
		s.cfg.ListenTLS = ""
		s.cfg.ListenPlain = ""
	})
	sub, tlsAddr, plain := h.srv.Addrs()
	if sub == nil || tlsAddr != nil || plain != nil {
		t.Fatalf("Addrs() = %v, %v, %v; want only submission", sub, tlsAddr, plain)
	}
}

// A listener that stops at runtime (not by Shutdown) is reported on Failed,
// so the process can exit and be restarted, and readiness turns off.
func TestListenerDiesAtRuntime(t *testing.T) {
	h := start(t, nil)
	select {
	case err := <-h.srv.Failed():
		t.Fatalf("Failed before any listener stopped: %v", err)
	default:
	}
	h.srv.mu.Lock()
	l := h.srv.listeners[lPlain]
	h.srv.mu.Unlock()
	_ = l.Close()

	select {
	case err := <-h.srv.Failed():
		if err == nil || !strings.Contains(err.Error(), "plain") {
			t.Fatalf("Failed = %v, want an error naming the plain listener", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("no error on Failed after the listener stopped")
	}
	if h.ready() {
		t.Fatal("/readyz ready with a dead listener")
	}
}

// Shutdown is not a failure.
func TestShutdownNotAFailure(t *testing.T) {
	h := start(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := h.srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-h.srv.Failed():
		t.Fatalf("Failed after Shutdown: %v", err)
	default:
	}
}

func TestTooLarge(t *testing.T) {
	h := start(t, func(s *setup) { s.cfg.MaxMessageBytes = 1024 })
	c := h.dialPlain(t)
	if err := c.Hello("client.example.org"); err != nil {
		t.Fatal(err)
	}
	if size, ok := c.MaxMessageSize(); !ok || size != 1024 {
		t.Fatalf("SIZE = %d %v, want 1024", size, ok)
	}
	authPlain(t, c)
	body := testMsg + strings.Repeat("0123456789abcdef\r\n", 4096/18)
	_, err := send(c, []string{"rcpt1@example.com"}, body)
	_ = wantSMTPError(t, err, 552, smtp.EnhancedCode{5, 3, 4})
	if n := len(h.be.messages()); n != 0 {
		t.Fatalf("backend got %d messages, want 0", n)
	}
	// The connection is still usable.
	if _, err := send(c, []string{"rcpt1@example.com"}, testMsg); err != nil {
		t.Fatalf("send after 552: %v", err)
	}
}

// A DATA line longer than go-smtp's default limit of 2000 bytes is accepted;
// a line over the bridge's limit is refused permanently, since a retry of the
// same message cannot succeed.
func TestLongLines(t *testing.T) {
	h := start(t, func(s *setup) { s.cfg.MaxMessageBytes = 4 << 20 })

	long := strings.Repeat("x", 3000)
	c := h.dialPlain(t)
	authPlain(t, c)
	if _, err := send(c, []string{"rcpt1@example.com"}, testMsg+long+"\r\n"); err != nil {
		t.Fatalf("send with a 3000-byte line: %v", err)
	}
	msgs := h.be.messages()
	if len(msgs) != 1 || msgs[0].Text == nil || !strings.Contains(*msgs[0].Text, long) {
		t.Fatalf("the 3000-byte line was not forwarded")
	}

	c2 := h.dialPlain(t)
	authPlain(t, c2)
	_, err := send(c2, []string{"rcpt1@example.com"}, testMsg+strings.Repeat("y", maxLineLength+1)+"\r\n")
	if msg := wantSMTPError(t, err, 550, smtp.EnhancedCode{5, 6, 0}); msg != "Line too long" {
		t.Fatalf("message = %q", msg)
	}
	if n := len(h.be.messages()); n != 1 {
		t.Fatalf("backend got %d messages, want only the first", n)
	}
	tx := logLines(t, h, "transaction")
	if len(tx) != 2 || tx[1]["result"] != "permfail" || tx[1]["smtp_code"] != 550.0 ||
		tx[1]["reason"] != "line_too_long" || tx[1]["enhanced_code"] != "5.6.0" {
		t.Fatalf("transaction lines = %v", tx)
	}
}

func TestTooManyRecipients(t *testing.T) {
	h := start(t, func(s *setup) { s.cfg.MaxRecipients = 2 })
	c := h.dialPlain(t)
	authPlain(t, c)
	_, err := send(c, []string{"a@example.com", "b@example.com", "c@example.com"}, testMsg)
	msg := wantSMTPError(t, err, 452, smtp.EnhancedCode{4, 5, 3})
	t.Logf("third RCPT: 452 4.5.3 %s", msg)
}

func TestBackendDefaultLimits(t *testing.T) {
	h := start(t, func(s *setup) {
		s.be.limits = bridge.Limits{MaxRecipients: 1, MaxMessageBytes: 4096}
	})
	c := h.dialPlain(t)
	if err := c.Hello("client.example.org"); err != nil {
		t.Fatal(err)
	}
	if size, ok := c.MaxMessageSize(); !ok || size != 4096 {
		t.Fatalf("SIZE = %d %v, want the backend default 4096", size, ok)
	}
	authPlain(t, c)
	_, err := send(c, []string{"a@example.com", "b@example.com"}, testMsg)
	_ = wantSMTPError(t, err, 452, smtp.EnhancedCode{4, 5, 3})
}

func TestBackendErrorMapped(t *testing.T) {
	h := start(t, nil)
	h.be.setScript(func(int) (bridge.Result, error) {
		return bridge.Result{}, &bridge.Error{Class: bridge.ClassRateLimited, Status: 429, Text: "Rate limited, retry later"}
	})
	c := h.dialPlain(t)
	authPlain(t, c)
	_, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	msg := wantSMTPError(t, err, 451, smtp.EnhancedCode{4, 7, 1})
	if msg != "Rate limited, retry later" {
		t.Fatalf("message = %q", msg)
	}
}

func TestProviderTextSanitised(t *testing.T) {
	h := start(t, nil)
	h.be.setScript(func(int) (bridge.Result, error) {
		return bridge.Result{}, &bridge.Error{
			Class: bridge.ClassInvalidMessage, Status: 422,
			Text: "bad\r\n250 2.0.0 injected " + strings.Repeat("x", 1<<20),
		}
	})
	c := h.dialPlain(t)
	authPlain(t, c)
	_, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	msg := wantSMTPError(t, err, 550, smtp.EnhancedCode{5, 6, 0})
	if strings.Contains(msg, "\n") || len(msg) > 200 {
		t.Fatalf("reply text not sanitised: len %d, %q", len(msg), msg[:40])
	}
	// The connection is in sync: the next command gets its own reply.
	if err := c.Noop(); err != nil {
		t.Fatalf("NOOP after the error: %v", err)
	}
}

func TestMalformedMessage(t *testing.T) {
	h := start(t, nil)
	c := h.dialPlain(t)
	authPlain(t, c)
	_, err := send(c, []string{"rcpt1@example.com"}, "To: rcpt1@example.com\r\nSubject: x\r\n\r\nbody\r\n")
	_ = wantSMTPError(t, err, 550, smtp.EnhancedCode{5, 6, 0})
	if n := len(h.be.messages()); n != 0 {
		t.Fatalf("backend got %d messages, want 0", n)
	}
}

func TestNoSlot(t *testing.T) {
	h := start(t, func(s *setup) {
		s.cfg.MaxConcurrentMessages = 1
		s.slotWait = 100 * time.Millisecond
	})
	block := h.be.setBlock()

	first := h.dialPlain(t)
	authPlain(t, first)
	firstDone := make(chan error, 1)
	go func() {
		_, err := send(first, []string{"rcpt1@example.com"}, testMsg)
		firstDone <- err
	}()
	select {
	case <-h.be.entered:
	case <-time.After(testTimeout):
		t.Fatal("first transaction did not reach the backend")
	}

	second := h.dialPlain(t)
	authPlain(t, second)
	begin := time.Now()
	_, err := send(second, []string{"rcpt1@example.com"}, testMsg)
	msg := wantSMTPError(t, err, 451, smtp.EnhancedCode{4, 3, 1})
	if msg != "Server busy, retry later" {
		t.Fatalf("message = %q", msg)
	}
	if d := time.Since(begin); d < 100*time.Millisecond {
		t.Fatalf("refused after %v, want at least the slot wait", d)
	}

	close(block)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first transaction: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("first transaction did not finish")
	}

	var refused bool
	for _, l := range logLines(t, h, "transaction") {
		if l["smtp_code"] == float64(451) && l["result"] == "tempfail" && l["reason"] == "busy" && l["enhanced_code"] == "4.3.1" {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("no tempfail transaction line for the slot refusal:\n%s", h.logs.String())
	}
}

func TestClientDisconnectMidData(t *testing.T) {
	h := start(t, func(s *setup) { s.cfg.MaxConcurrentMessages = 1 })

	r := dialRaw(t, h.plain, nil)
	r.expect(250, "EHLO client.example.org")
	r.expect(235, "AUTH PLAIN %s", b64("\x00u\x00p"))
	r.expect(250, "MAIL FROM:<sender@example.org>")
	r.expect(250, "RCPT TO:<rcpt1@example.com>")
	r.expect(354, "DATA")
	if _, err := io.WriteString(r.c, testMsg[:len(testMsg)/2]); err != nil {
		t.Fatal(err)
	}
	_ = r.c.Close()
	waitFor(t, "the dropped connection to be closed", func() bool { return h.srv.tracker.Open() == 0 })
	waitFor(t, "the read_failed transaction line", func() bool {
		tx := logLines(t, h, "transaction")
		return len(tx) == 1 && tx[0]["reason"] == "read_failed" && tx[0]["smtp_code"] == 451.0
	})

	c := h.dialPlain(t)
	authPlain(t, c)
	got, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	if err != nil {
		t.Fatalf("send after a dropped client: %v", err)
	}
	if got != "2.0.0 Message accepted for delivery id=fake-1" {
		t.Fatalf("reply = %q (the dropped message must not have been sent)", got)
	}
	if n := len(h.be.messages()); n != 1 {
		t.Fatalf("backend got %d messages, want 1", n)
	}
	if err := c.Quit(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "open count back to 0", func() bool { return h.srv.tracker.Open() == 0 })
}

// go-smtp always offers CHUNKING and runs Data on a goroutine of its own for
// BDAT. A chunked message is sent; a chunked transfer aborted by RSET sends
// nothing and leaves nothing that holds up Shutdown.
func TestBDAT(t *testing.T) {
	h := start(t, nil)
	r := dialRaw(t, h.plain, nil)
	r.expect(250, "EHLO client.example.org")
	r.expect(235, "AUTH PLAIN %s", b64("\x00u\x00p"))

	bdat := func(chunk, last string) (int, string) {
		t.Helper()
		if err := r.tp.PrintfLine("BDAT %d%s", len(chunk), last); err != nil {
			t.Fatal(err)
		}
		if _, err := r.tp.W.WriteString(chunk); err != nil {
			t.Fatal(err)
		}
		if err := r.tp.W.Flush(); err != nil {
			t.Fatal(err)
		}
		return r.read()
	}

	r.expect(250, "MAIL FROM:<sender@example.org>")
	r.expect(250, "RCPT TO:<rcpt1@example.com>")
	if code, msg := bdat(testMsg[:20], ""); code != 250 {
		t.Fatalf("first chunk: %d %s", code, msg)
	}
	if code, msg := bdat(testMsg[20:], " LAST"); code != 250 || msg != "2.0.0 Message accepted for delivery id=fake-1" {
		t.Fatalf("last chunk: %d %s", code, msg)
	}

	r.expect(250, "MAIL FROM:<sender@example.org>")
	r.expect(250, "RCPT TO:<rcpt1@example.com>")
	if code, msg := bdat(testMsg[:20], ""); code != 250 {
		t.Fatalf("chunk: %d %s", code, msg)
	}
	r.expect(250, "RSET")
	r.expect(250, "NOOP")

	// An empty chunk lets RSET overlap Data before it has read anything. On
	// a new connection: go-smtp v0.26.0 races on its own state when a BDAT
	// follows an aborted one on the same connection (conn.go:1045 vs 1072).
	r = dialRaw(t, h.plain, nil)
	r.expect(250, "EHLO client.example.org")
	r.expect(235, "AUTH PLAIN %s", b64("\x00u\x00p"))
	r.expect(250, "MAIL FROM:<sender@example.org>")
	r.expect(250, "RCPT TO:<rcpt1@example.com>")
	if code, msg := bdat("", ""); code != 250 {
		t.Fatalf("empty chunk: %d %s", code, msg)
	}
	r.expect(250, "RSET")
	r.expect(250, "NOOP")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown after an aborted BDAT transfer: %v", err)
	}
	if n := len(h.be.messages()); n != 1 {
		t.Fatalf("backend got %d messages, want 1", n)
	}
}

func TestShutdown(t *testing.T) {
	h := start(t, nil)
	block := h.be.setBlock()

	busy := h.dialPlain(t)
	authPlain(t, busy)
	busyDone := make(chan struct {
		reply string
		err   error
	}, 1)
	go func() {
		reply, err := send(busy, []string{"rcpt1@example.com"}, testMsg)
		busyDone <- struct {
			reply string
			err   error
		}{reply, err}
	}()
	select {
	case <-h.be.entered:
	case <-time.After(testTimeout):
		t.Fatal("transaction did not reach the backend")
	}

	idle := h.dialSubmission(t)
	authPlain(t, idle)
	afterMail := h.dialImplicit(t)
	authPlain(t, afterMail)
	if err := afterMail.Mail("sender@example.org", nil); err != nil {
		t.Fatal(err)
	}
	afterRcpt := h.dialPlain(t)
	authPlain(t, afterRcpt)
	if err := afterRcpt.Mail("sender@example.org", nil); err != nil {
		t.Fatal(err)
	}
	if err := afterRcpt.Rcpt("rcpt1@example.com", nil); err != nil {
		t.Fatal(err)
	}

	begin := time.Now()
	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownDone <- h.srv.Shutdown(ctx)
	}()
	waitFor(t, "/readyz to turn not ready", func() bool { return !h.ready() })

	checkRefused := func(name string, err error) {
		t.Helper()
		var se *smtp.SMTPError
		if errors.As(err, &se) {
			if se.Code != 421 || se.EnhancedCode != (smtp.EnhancedCode{4, 3, 2}) || se.Message != "Service shutting down" {
				t.Fatalf("%s: reply %d %v %q, want 421 4.3.2 Service shutting down", name, se.Code, se.EnhancedCode, se.Message)
			}
			return
		}
		if err == nil {
			t.Fatalf("%s: accepted after shutdown began", name)
		}
		t.Logf("%s: connection closed: %v", name, err)
	}
	checkRefused("MAIL on the idle connection", idle.Mail("sender@example.org", nil))
	checkRefused("RCPT after MAIL", afterMail.Rcpt("rcpt1@example.com", nil))
	w, err := afterRcpt.Data()
	if err != nil {
		t.Fatalf("DATA after RCPT: %v", err)
	}
	if _, err := io.WriteString(w, testMsg); err != nil {
		t.Fatal(err)
	}
	_ = wantSMTPError(t, w.Close(), 421, smtp.EnhancedCode{4, 3, 2})
	var shutdownLine bool
	for _, l := range logLines(t, h, "transaction") {
		if l["smtp_code"] == 421.0 && l["reason"] == "shutdown" && l["enhanced_code"] == "4.3.2" {
			shutdownLine = true
		}
	}
	if !shutdownLine {
		t.Fatalf("no transaction line with reason shutdown:\n%s", h.logs.String())
	}

	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned (%v) while a transaction holds a slot", err)
	default:
	}

	close(block)
	select {
	case res := <-busyDone:
		if res.err != nil {
			t.Fatalf("in-flight transaction: %v", res.err)
		}
		if res.reply != "2.0.0 Message accepted for delivery id=fake-1" {
			t.Fatalf("in-flight reply = %q", res.reply)
		}
	case <-time.After(testTimeout):
		t.Fatal("in-flight transaction did not finish")
	}
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("Shutdown did not return")
	}
	if d := time.Since(begin); d > 3*time.Second {
		t.Fatalf("Shutdown took %v, want well under the 5s grace", d)
	}
	if h.ready() {
		t.Fatal("/readyz ready after Shutdown")
	}
	waitFor(t, "all connections closed", func() bool { return h.srv.tracker.Open() == 0 })
	for _, addr := range []string{h.sub, h.tls, h.plain} {
		if c, err := net.DialTimeout("tcp", addr, testTimeout); err == nil {
			_ = c.Close()
			t.Fatalf("dial %s after Shutdown succeeded", addr)
		}
	}
}

// Shutdown must not close a connection between the end of Data and the
// moment go-smtp has written its reply. The hook holds Data's return until
// Shutdown has finished, or for a bounded time when Shutdown (correctly)
// keeps waiting.
func TestShutdownWaitsForReply(t *testing.T) {
	shutdownDone := make(chan error, 1)
	h := start(t, func(s *setup) {
		s.hook = func() {
			select {
			case err := <-shutdownDone:
				shutdownDone <- err
			case <-time.After(200 * time.Millisecond):
			}
		}
	})
	block := h.be.setBlock()

	c := h.dialPlain(t)
	authPlain(t, c)
	done := make(chan error, 1)
	go func() {
		_, err := send(c, []string{"rcpt1@example.com"}, testMsg)
		done <- err
	}()
	select {
	case <-h.be.entered:
	case <-time.After(testTimeout):
		t.Fatal("transaction did not reach the backend")
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownDone <- h.srv.Shutdown(ctx)
	}()
	waitFor(t, "/readyz to turn not ready", func() bool { return !h.ready() })
	close(block)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("in-flight transaction lost its reply: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("in-flight transaction did not finish")
	}
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("Shutdown did not return")
	}
}

func TestShutdownGraceExpires(t *testing.T) {
	h := start(t, nil)
	block := h.be.setBlock()
	t.Cleanup(func() { close(block) })

	busy := h.dialPlain(t)
	authPlain(t, busy)
	busyDone := make(chan error, 1)
	go func() {
		_, err := send(busy, []string{"rcpt1@example.com"}, testMsg)
		busyDone <- err
	}()
	select {
	case <-h.be.entered:
	case <-time.After(testTimeout):
		t.Fatal("transaction did not reach the backend")
	}
	idle := dialRaw(t, h.plain, nil)
	idle.expect(250, "EHLO client.example.org")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := h.srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want context.DeadlineExceeded", err)
	}

	if got := h.srv.tracker.Open(); got != 0 {
		t.Fatalf("open connections after Shutdown = %d, want 0", got)
	}
	if _, err := idle.c.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle connection still open")
	}
	select {
	case err := <-busyDone:
		if err == nil {
			t.Fatal("in-flight transaction succeeded although its connection was closed")
		}
	case <-time.After(testTimeout):
		t.Fatal("in-flight client did not notice the closed connection")
	}
}

func TestTransactionLogAndMetrics(t *testing.T) {
	h := start(t, nil)
	h.be.setScript(func(n int) (bridge.Result, error) {
		if n == 1 {
			return bridge.Result{MessageID: "fake-1", Status: 202}, nil
		}
		return bridge.Result{}, &bridge.Error{Class: bridge.ClassUnavailable, Status: 503, Code: "SERVER_ERROR", Text: "Lettermint temporarily unavailable"}
	})
	c := h.dialPlain(t)
	authPlain(t, c)
	if _, err := send(c, []string{"rcpt1@example.com", "rcpt2@example.com"}, testMsg); err != nil {
		t.Fatalf("first send: %v", err)
	}
	_, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	_ = wantSMTPError(t, err, 451, smtp.EnhancedCode{4, 3, 0})

	lines := logLines(t, h, "transaction")
	if len(lines) != 2 {
		t.Fatalf("got %d transaction lines, want 2:\n%s", len(lines), h.logs.String())
	}
	want := []map[string]any{
		{"level": "INFO", "result": "sent", "smtp_code": 250.0, "enhanced_code": "2.0.0", "reason": "", "provider_status": 202.0, "message_id": "fake-1", "recipients": 2.0},
		{"level": "WARN", "result": "tempfail", "smtp_code": 451.0, "enhanced_code": "4.3.0", "reason": "unavailable", "provider_status": 503.0, "provider_code": "SERVER_ERROR", "recipients": 1.0},
	}
	for i, w := range want {
		for k, v := range w {
			if lines[i][k] != v {
				t.Errorf("line %d: %s = %v, want %v", i+1, k, lines[i][k], v)
			}
		}
		for k, v := range map[string]any{
			"backend": "fake", "credential_fp": "fp-u", "client_ip": "127.0.0.1",
			"sender_domain": "example.org", "size_bytes": float64(len(testMsg)),
		} {
			if lines[i][k] != v {
				t.Errorf("line %d: %s = %v, want %v", i+1, k, lines[i][k], v)
			}
		}
	}
	if strings.Contains(h.logs.String(), "Lettermint temporarily unavailable") {
		t.Error("log contains the SMTP reply text")
	}

	for _, tc := range []struct {
		name   string
		labels map[string]string
	}{
		{"smtp_bridge_messages_total", map[string]string{"result": "sent"}},
		{"smtp_bridge_messages_total", map[string]string{"result": "tempfail"}},
		{"smtp_bridge_backend_requests_total", map[string]string{"backend": "fake", "status": "202"}},
		{"smtp_bridge_backend_requests_total", map[string]string{"backend": "fake", "status": "503"}},
	} {
		if v, ok := metricValue(t, h, tc.name, tc.labels); !ok || v != 1 {
			t.Errorf("%s%v = %v (present %v), want 1", tc.name, tc.labels, v, ok)
		}
	}
}

func TestEmptyMessageID(t *testing.T) {
	h := start(t, nil)
	h.be.setScript(func(int) (bridge.Result, error) { return bridge.Result{Status: 202}, nil })
	c := h.dialPlain(t)
	authPlain(t, c)
	got, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if got != "2.0.0 Message accepted for delivery" {
		t.Fatalf("reply = %q", got)
	}
	warn := logLines(t, h, "provider accepted the message without a readable id")
	if len(warn) != 1 || warn[0]["level"] != "WARN" {
		t.Fatalf("want one warning line, got %v:\n%s", warn, h.logs.String())
	}
	if tx := logLines(t, h, "transaction"); len(tx) != 1 || tx[0]["result"] != "sent" {
		t.Fatalf("transaction lines = %v", tx)
	}
}

func TestParseFailureLogged(t *testing.T) {
	h := start(t, nil)
	c := h.dialPlain(t)
	authPlain(t, c)
	_, err := send(c, []string{"rcpt1@example.com"}, "Subject: x\r\n\r\nbody\r\n")
	_ = wantSMTPError(t, err, 550, smtp.EnhancedCode{5, 6, 0})

	tx := logLines(t, h, "transaction")
	if len(tx) != 1 || tx[0]["result"] != "permfail" || tx[0]["smtp_code"] != 550.0 ||
		tx[0]["reason"] != "malformed" || tx[0]["enhanced_code"] != "5.6.0" {
		t.Fatalf("transaction lines = %v", tx)
	}
	if v, ok := metricValue(t, h, "smtp_bridge_messages_total", map[string]string{"result": "permfail"}); !ok || v != 1 {
		t.Fatalf("permfail messages = %v %v, want 1", v, ok)
	}
	if hasMetric(t, h, "smtp_bridge_backend_requests_total") {
		t.Fatal("a backend request was counted for a parse failure")
	}
}

// A message over the MIME part limit is refused like any malformed message:
// one transaction line, and no warning line per part.
func TestPartLimitRefused(t *testing.T) {
	h := start(t, nil)
	c := h.dialPlain(t)
	authPlain(t, c)
	var b strings.Builder
	b.WriteString("From: sender@example.org\r\nTo: rcpt1@example.com\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n")
	for i := range 1001 {
		fmt.Fprintf(&b, "--b\r\nContent-Type: application/x-t%d\r\n\r\nx\r\n", i)
	}
	b.WriteString("--b--\r\n")
	_, err := send(c, []string{"rcpt1@example.com"}, b.String())
	_ = wantSMTPError(t, err, 550, smtp.EnhancedCode{5, 6, 0})

	if tx := logLines(t, h, "transaction"); len(tx) != 1 || tx[0]["result"] != "permfail" {
		t.Fatalf("transaction lines = %v", tx)
	}
	if w := logLines(t, h, "message warning"); len(w) != 0 {
		t.Fatalf("%d warning lines", len(w))
	}
}

// A provider error status whose body could not be read: the status is logged,
// and so is the read failure.
// A message over the header field limit is refused like any malformed message,
// with one transaction line.
func TestHeaderFieldLimitRefused(t *testing.T) {
	h := start(t, func(s *setup) { s.cfg.MaxMessageBytes = 4 << 20 })
	c := h.dialPlain(t)
	authPlain(t, c)
	msg := "From: sender@example.org\r\nTo: rcpt1@example.com\r\n" +
		strings.Repeat("a:\r\n", 10000) + "\r\nbody\r\n"
	_, err := send(c, []string{"rcpt1@example.com"}, msg)
	if text := wantSMTPError(t, err, 550, smtp.EnhancedCode{5, 6, 0}); text != "Malformed message" {
		t.Fatalf("reply text %q", text)
	}

	// Over the 1 MiB header byte budget: refused the same way. The field is
	// folded so no line comes near the SMTP line limit.
	msg = "From: sender@example.org\r\nTo: rcpt1@example.com\r\nSubject: a\r\n" +
		strings.Repeat(" "+strings.Repeat("a", 900)+"\r\n", (2<<20)/903) + "\r\nbody\r\n"
	_, err = send(c, []string{"rcpt1@example.com"}, msg)
	if text := wantSMTPError(t, err, 550, smtp.EnhancedCode{5, 6, 0}); text != "Malformed message" {
		t.Fatalf("reply text %q", text)
	}
	tx := logLines(t, h, "transaction")
	if len(tx) != 2 {
		t.Fatalf("transaction lines = %v", tx)
	}
	for _, l := range tx {
		if l["result"] != "permfail" || l["reason"] != "malformed" {
			t.Fatalf("transaction lines = %v", tx)
		}
	}
}

func TestUnreadableErrorBodyLogged(t *testing.T) {
	h := start(t, nil)
	h.be.setScript(func(n int) (bridge.Result, error) {
		if n == 1 {
			return bridge.Result{}, &bridge.Error{Class: bridge.ClassUnreachable, Status: 409, Text: "Upstream unreachable",
				Cause: errors.New("unexpected EOF")}
		}
		return bridge.Result{}, &bridge.Error{Class: bridge.ClassAuthRejected, Status: 401, Text: "Lettermint rejected the token",
			Cause: errors.New("unexpected EOF")}
	})
	c := h.dialPlain(t)
	authPlain(t, c)
	_, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	_ = wantSMTPError(t, err, 451, smtp.EnhancedCode{4, 4, 1})
	_, _ = send(c, []string{"rcpt1@example.com"}, testMsg)

	tx := logLines(t, h, "transaction")
	if len(tx) != 2 || tx[0]["provider_status"] != 409.0 || tx[1]["provider_status"] != 401.0 {
		t.Fatalf("transaction lines = %v", tx)
	}
	warn := logLines(t, h, "provider response unreadable")
	if len(warn) != 2 || warn[0]["cause"] != "unexpected EOF" || warn[0]["provider_status"] != 409.0 {
		t.Fatalf("warning lines = %v:\n%s", warn, h.logs.String())
	}
	if len(logLines(t, h, "provider unreachable")) != 0 {
		t.Fatal("logged as unreachable")
	}
}

func TestBackendRequestStatus(t *testing.T) {
	h := start(t, nil)
	h.be.setScript(func(n int) (bridge.Result, error) {
		if n == 1 {
			return bridge.Result{}, bridge.Invalid("Message needs a body") // no request made
		}
		return bridge.Result{}, &bridge.Error{
			Class: bridge.ClassUnreachable, Status: 0, Text: "Upstream unreachable",
			Cause: errors.New("proxyconnect tcp: dial tcp 192.0.2.1:3128: connection refused"),
		}
	})
	c := h.dialPlain(t)
	authPlain(t, c)
	_, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	_ = wantSMTPError(t, err, 550, smtp.EnhancedCode{5, 6, 0})
	if hasMetric(t, h, "smtp_bridge_backend_requests_total") {
		t.Fatal("a backend request was counted for an invalid message without status")
	}

	_, err = send(c, []string{"rcpt1@example.com"}, testMsg)
	_ = wantSMTPError(t, err, 451, smtp.EnhancedCode{4, 4, 1})
	if v, ok := metricValue(t, h, "smtp_bridge_backend_requests_total", map[string]string{"backend": "fake", "status": "error"}); !ok || v != 1 {
		t.Fatalf("unreachable request = %v %v, want 1 with status error", v, ok)
	}
	tx := logLines(t, h, "transaction")
	if len(tx) != 2 || tx[1]["provider_status"] != 0.0 || tx[1]["result"] != "tempfail" ||
		tx[1]["reason"] != "unreachable" || tx[1]["enhanced_code"] != "4.4.1" {
		t.Fatalf("transaction lines = %v", tx)
	}
	if tx[0]["reason"] != "invalid_message" {
		t.Fatalf("reason of the refused message = %v, want invalid_message", tx[0]["reason"])
	}
	// The transport error of an unreachable provider is logged once, at warn.
	warn := logLines(t, h, "provider unreachable")
	if len(warn) != 1 || warn[0]["level"] != "WARN" ||
		warn[0]["cause"] != "proxyconnect tcp: dial tcp 192.0.2.1:3128: connection refused" {
		t.Fatalf("unreachable warning lines = %v:\n%s", warn, h.logs.String())
	}
}

func hasMetric(t *testing.T, h *harness, name string) bool {
	t.Helper()
	mfs, err := h.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name {
			return true
		}
	}
	return false
}

// The library's error log goes to the JSON logger, never to stderr. A failed
// handshake on the implicit TLS listener is reported through it.
func TestErrorLogIsJSON(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	restored := false
	restore := func() {
		if !restored {
			os.Stderr = stderr
			_ = w.Close()
			restored = true
		}
	}
	t.Cleanup(restore)

	h := start(t, nil)
	c, err := net.Dial("tcp", h.tls)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "EHLO not-tls.example.org\r\n")
	_, _ = io.ReadAll(c) // the server closes the connection
	_ = c.Close()

	waitFor(t, "the handshake error in the JSON log", func() bool {
		for _, l := range logLines(t, h, "smtp server error") {
			if l["level"] == "WARN" && strings.Contains(l["error"].(string), "tls") {
				return true
			}
		}
		return false
	})

	restore()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("written to stderr: %q", out)
	}
}
