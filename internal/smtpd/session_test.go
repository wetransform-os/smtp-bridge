package smtpd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-smtp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
	"github.com/wetransform-os/smtp-bridge/internal/observability"
)

// Two replies left pending (go-smtp's BDAT race can let a Data finish after
// the Reset meant for it) are both released by the next Reset, so Shutdown
// does not wait for the full grace period.
func TestResetReleasesAllPendingReplies(t *testing.T) {
	cfg := &config.Config{ListenPlain: "127.0.0.1:0", MaxSessions: 10, MaxConcurrentMessages: 2}
	srv, err := New(cfg, newFakeBackend(), slog.New(slog.NewTextHandler(io.Discard, nil)),
		observability.NewMetrics(prometheus.NewRegistry()), &observability.Health{})
	if err != nil {
		t.Fatal(err)
	}
	sess := &session{srv: srv}
	for range 2 {
		if reply := srv.acquire(); reply != nil {
			t.Fatalf("acquire: %v", reply)
		}
		srv.releaseSlot()
		sess.holdForReply()
	}
	sess.Reset()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v, want nil (a shutdown token leaked)", err)
	}
}

// A panic in the backend is logged and counted as a 421 tempfail with a fixed
// text, never the panic value, and leaves no slot, session or shutdown token
// behind.
func TestBackendPanic(t *testing.T) {
	h := start(t, func(s *setup) { s.cfg.MaxConcurrentMessages = 1 })
	h.be.setScript(func(n int) (bridge.Result, error) {
		if n == 1 {
			panic("secret-subject-in-panic")
		}
		return bridge.Result{MessageID: "fake-2", Status: 202}, nil
	})

	c := h.dialPlain(t)
	authPlain(t, c)
	_, err := send(c, []string{"rcpt1@example.com"}, testMsg)
	_ = wantSMTPError(t, err, 421, smtp.EnhancedCode{4, 0, 0})

	tx := logLines(t, h, "transaction")
	if len(tx) != 1 || tx[0]["result"] != "tempfail" || tx[0]["smtp_code"] != 421.0 || tx[0]["reason"] != "panic" {
		t.Fatalf("transaction lines = %v", tx)
	}
	if v, ok := metricValue(t, h, "smtp_bridge_messages_total", map[string]string{"result": "tempfail"}); !ok || v != 1 {
		t.Fatalf("tempfail messages = %v %v, want 1", v, ok)
	}
	if strings.Contains(h.logs.String(), "secret-subject-in-panic") {
		t.Fatalf("the panic value was logged:\n%s", h.logs.String())
	}

	c2 := h.dialPlain(t)
	authPlain(t, c2)
	got, err := send(c2, []string{"rcpt1@example.com"}, testMsg)
	if err != nil {
		t.Fatalf("send after the panic (slot not released?): %v", err)
	}
	if got != "2.0.0 Message accepted for delivery id=fake-2" {
		t.Fatalf("reply = %q", got)
	}
	_ = c2.Quit()
	waitFor(t, "session gauge back to 0", func() bool {
		v, _ := metricValue(t, h, "smtp_bridge_sessions_active", nil)
		return v == 0
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown after a panic: %v", err)
	}
}

// A chunked transfer stopped by go-smtp's own BDAT size check (552) or by RSET
// ends Data with ErrDataReset. Data cannot tell the two apart, and no reply of
// its own reaches the client, so the transaction is logged and counted as
// "aborted" with no SMTP code, not as a 451 tempfail.
func TestBDATAbortedLogged(t *testing.T) {
	h := start(t, func(s *setup) { s.cfg.MaxMessageBytes = 1024 })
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
	if code, msg := bdat(testMsg, ""); code != 250 {
		t.Fatalf("first chunk: %d %s", code, msg)
	}
	if code, msg := bdat(strings.Repeat("x", 2000), " LAST"); code != 552 {
		t.Fatalf("oversized chunk: %d %s, want 552", code, msg)
	}
	waitFor(t, "the aborted transaction line", func() bool { return len(logLines(t, h, "transaction")) == 1 })

	tx := logLines(t, h, "transaction")
	if tx[0]["result"] != "aborted" || tx[0]["smtp_code"] != 0.0 {
		t.Fatalf("transaction = %v, want result aborted, smtp_code 0", tx[0])
	}
	if v, ok := metricValue(t, h, "smtp_bridge_messages_total", map[string]string{"result": "aborted"}); !ok || v != 1 {
		t.Fatalf("aborted messages = %v %v, want 1", v, ok)
	}
	if _, ok := metricValue(t, h, "smtp_bridge_messages_total", map[string]string{"result": "tempfail"}); ok {
		t.Fatal("an aborted transfer was counted as tempfail")
	}
	if n := len(h.be.messages()); n != 0 {
		t.Fatalf("backend got %d messages, want 0", n)
	}
}

// errReader fails every read with err.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// Only go-smtp's size limit is logged as too_large; another library reply
// from the data reader is passed through unchanged, with no reason.
func TestDataReaderLibraryErrors(t *testing.T) {
	other := &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 0, 0}, Message: "other"}
	for _, tc := range []struct {
		err    *smtp.SMTPError
		reason string
	}{
		{smtp.ErrDataTooLarge, "too_large"},
		{other, ""},
	} {
		var logs syncBuffer
		cfg := &config.Config{ListenPlain: "127.0.0.1:0", MaxSessions: 10, MaxConcurrentMessages: 1}
		srv, err := New(cfg, newFakeBackend(), observability.NewLogger(&logs, slog.LevelDebug),
			observability.NewMetrics(prometheus.NewRegistry()), &observability.Health{})
		if err != nil {
			t.Fatal(err)
		}
		sess := &session{srv: srv}
		got := sess.Data(errReader{tc.err})
		if !errors.Is(got, tc.err) {
			t.Fatalf("Data = %v, want %v unchanged", got, tc.err)
		}
		sess.Reset()
		var line map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(logs.String())), &line); err != nil {
			t.Fatalf("log: %v: %q", err, logs.String())
		}
		if line["reason"] != tc.reason || line["smtp_code"] != float64(tc.err.Code) {
			t.Errorf("%d: transaction = %v, want reason %q", tc.err.Code, line, tc.reason)
		}
	}
}
