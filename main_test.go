package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/wetransform-os/smtp-bridge/internal/smtpd"
	"github.com/wetransform-os/smtp-bridge/internal/testutil"
)

// syncBuffer is a log sink that is safe to read while run writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// addrFromLog returns the addr of the first log line with the given message
// and (when set) listener attribute.
func addrFromLog(logs, msg, listener string) string {
	for line := range strings.SplitSeq(logs, "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil || rec["msg"] != msg {
			continue
		}
		if listener != "" && rec["listener"] != listener {
			continue
		}
		if a, ok := rec["addr"].(string); ok {
			return a
		}
	}
	return ""
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func envFunc(env map[string]string) (func(string) string, func(string) (string, bool)) {
	return func(k string) string { return env[k] },
		func(k string) (string, bool) { v, ok := env[k]; return v, ok }
}

type runResult struct {
	cancel  context.CancelFunc
	done    chan error
	logs    *syncBuffer
	stopped bool
}

func startRun(t *testing.T, env map[string]string) *runResult {
	t.Helper()
	return startRunSignals(t, env, make(chan os.Signal))
}

func startRunSignals(t *testing.T, env map[string]string, sighup <-chan os.Signal) *runResult {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	getenv, lookup := envFunc(env)
	r := &runResult{cancel: cancel, done: make(chan error, 1), logs: &syncBuffer{}}
	go func() { r.done <- run(ctx, getenv, lookup, r.logs, sighup) }()
	t.Cleanup(func() {
		cancel()
		if r.stopped {
			return
		}
		select {
		case err := <-r.done:
			_ = err
		case <-time.After(5 * time.Second):
		}
	})
	return r
}

func (r *runResult) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	r.stopped = true
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatalf("run returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return within 2s of cancel")
	}
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec,noctx // test against a local listener
	if err != nil {
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRunInvalidConfig(t *testing.T) {
	env := map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION": "",
		"SMTP_BRIDGE_METRICS_LISTEN":    "127.0.0.1:0",
	}
	getenv, lookup := envFunc(env)
	var stderr syncBuffer
	err := run(context.Background(), getenv, lookup, &stderr, make(chan os.Signal))
	if err == nil {
		t.Fatal("run returned nil, want a configuration error")
	}
	if !strings.Contains(stderr.String(), "SMTP_BRIDGE_LISTEN") {
		t.Errorf("stderr does not name the variable: %q", stderr.String())
	}
	if a := addrFromLog(stderr.String(), "metrics listener started", ""); a != "" {
		t.Errorf("metrics listener started despite invalid config: %s", a)
	}
}

func TestRunStartsAndStops(t *testing.T) {
	r := startRun(t, map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION": "",
		"SMTP_BRIDGE_LISTEN_PLAIN":      "127.0.0.1:0",
		"SMTP_BRIDGE_METRICS_LISTEN":    "127.0.0.1:0",
	})
	var metricsAddr string
	waitFor(t, "metrics address", func() bool {
		metricsAddr = addrFromLog(r.logs.String(), "metrics listener started", "")
		return metricsAddr != ""
	})
	waitFor(t, "readiness", func() bool {
		code, _ := get(t, "http://"+metricsAddr+"/readyz")
		return code == http.StatusOK
	})
	_, body := get(t, "http://"+metricsAddr+"/metrics")
	if !strings.Contains(body, "smtp_bridge_sessions_active") {
		t.Errorf("/metrics lacks smtp_bridge_sessions_active")
	}
	logs := r.logs.String()
	if !strings.Contains(logs, "plain SMTP listener is on") {
		t.Errorf("no plain listener warning in logs")
	}
	if !strings.Contains(logs, `"msg":"smtp-bridge started"`) || !strings.Contains(logs, `"backend":"lettermint"`) {
		t.Errorf("no start-up line with the backend in logs: %s", logs)
	}
	r.stop(t)
}

func TestRunMetricsOff(t *testing.T) {
	r := startRun(t, map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION": "",
		"SMTP_BRIDGE_LISTEN_PLAIN":      "127.0.0.1:0",
		"SMTP_BRIDGE_METRICS_LISTEN":    "",
	})
	waitFor(t, "start-up line", func() bool {
		return strings.Contains(r.logs.String(), `"msg":"smtp-bridge started"`)
	})
	if a := addrFromLog(r.logs.String(), "metrics listener started", ""); a != "" {
		t.Errorf("metrics listener started although it is off: %s", a)
	}
	r.stop(t)
}

// An http:// API URL to a host other than loopback sends the token in clear
// text: the bridge starts, with a warning.
func TestRunWarnsOnClearTextAPIURL(t *testing.T) {
	const warning = `"msg":"the provider API URL is not https, the token is sent in clear text"`
	for url, want := range map[string]bool{
		"http://api.example.com/v1":    true,
		"http://192.0.2.10:8025/v1":    true,
		"http://localhost:8025/v1":     false,
		"http://127.0.0.1:8025/v1":     false,
		"http://[::1]:8025/v1":         false,
		"https://api.example.com/v1":   false,
		"https://localhost:8025/v1":    false,
		"http://localhost.example.com": true,
	} {
		t.Run(url, func(t *testing.T) {
			r := startRun(t, map[string]string{
				"SMTP_BRIDGE_LISTEN_SUBMISSION":  "",
				"SMTP_BRIDGE_LISTEN_PLAIN":       "127.0.0.1:0",
				"SMTP_BRIDGE_METRICS_LISTEN":     "",
				"SMTP_BRIDGE_LETTERMINT_API_URL": url,
			})
			waitFor(t, "start-up line", func() bool {
				return strings.Contains(r.logs.String(), `"msg":"smtp-bridge started"`)
			})
			if got := strings.Contains(r.logs.String(), warning); got != want {
				t.Errorf("clear text warning logged = %v, want %v:\n%s", got, want, r.logs.String())
			}
			r.stop(t)
		})
	}
}

func TestRunSendsMessage(t *testing.T) {
	const token = "lm_testtoken123"
	gotToken := make(chan string, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotToken <- req.Header.Get("x-lettermint-token")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"message_id":"dev-1","status":"pending"}`)
	}))
	defer provider.Close()

	r := startRun(t, map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION":  "",
		"SMTP_BRIDGE_LISTEN_PLAIN":       "127.0.0.1:0",
		"SMTP_BRIDGE_METRICS_LISTEN":     "",
		"SMTP_BRIDGE_LETTERMINT_API_URL": provider.URL + "/v1",
	})
	var addr string
	waitFor(t, "plain listener", func() bool {
		addr = addrFromLog(r.logs.String(), "SMTP listener started", "plain")
		return addr != ""
	})

	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Auth(sasl.NewPlainClient("", "lettermint", token)); err != nil {
		t.Fatalf("auth: %v", err)
	}
	if err := c.Mail("sender@example.org", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Rcpt("rcpt@example.com", nil); err != nil {
		t.Fatal(err)
	}
	w, err := c.Data()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprint(w, "From: sender@example.org\r\nTo: rcpt@example.com\r\nSubject: Hi\r\n\r\nHello\r\n")
	resp, err := w.CloseWithResponse()
	if err != nil {
		t.Fatalf("data: %v", err)
	}
	if !strings.Contains(resp.StatusText, "Message accepted for delivery id=dev-1") {
		t.Errorf("reply text = %q, want the acceptance with id=dev-1", resp.StatusText)
	}
	if got := <-gotToken; got != token {
		t.Errorf("provider got token %q, want the submitted one", got)
	}
	if strings.Contains(r.logs.String(), token) {
		t.Error("token appears in logs")
	}
	r.stop(t)
}

// servedCert returns the DER of the certificate the submission listener
// presents after STARTTLS.
func servedCert(t *testing.T, addr string) []byte {
	t.Helper()
	c, err := smtp.DialStartTLS(addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}) //nolint:gosec // identifies the served certificate, nothing is sent
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Noop(); err != nil { // completes the lazy handshake
		t.Fatalf("noop: %v", err)
	}
	st, ok := c.TLSConnectionState()
	if !ok || len(st.PeerCertificates) == 0 {
		t.Fatal("no TLS connection state")
	}
	return st.PeerCertificates[0].Raw
}

func certDER(t *testing.T, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(b)
	if block == nil {
		t.Fatalf("%s holds no PEM block", file)
	}
	return block.Bytes
}

func TestRunReloadsCertificateOnSIGHUP(t *testing.T) {
	certFile, keyFile, _ := testutil.NewCert(t)
	newCertFile, newKeyFile, _ := testutil.NewCert(t)
	oldDER, newDER := certDER(t, certFile), certDER(t, newCertFile)

	sighup := make(chan os.Signal, 1)
	r := startRunSignals(t, map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION": "127.0.0.1:0",
		"SMTP_BRIDGE_METRICS_LISTEN":    "",
		"SMTP_BRIDGE_TLS_CERT_FILE":     certFile,
		"SMTP_BRIDGE_TLS_KEY_FILE":      keyFile,
	}, sighup)
	var addr string
	waitFor(t, "submission listener", func() bool {
		addr = addrFromLog(r.logs.String(), "SMTP listener started", "submission")
		return addr != ""
	})
	if !bytes.Equal(servedCert(t, addr), oldDER) {
		t.Fatal("the listener does not serve the original certificate")
	}

	// Replace the files but keep their modification times: the handshake's
	// own change detection must not notice, only the signal can.
	times := map[string]time.Time{}
	for _, f := range []string{certFile, keyFile} {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		times[f] = fi.ModTime()
	}
	for from, to := range map[string]string{newCertFile: certFile, newKeyFile: keyFile} {
		b, err := os.ReadFile(from) //nolint:gosec // test file
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o600); err != nil { //nolint:gosec // test file
			t.Fatal(err)
		}
		if err := os.Chtimes(to, times[to], times[to]); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(servedCert(t, addr), oldDER) {
		t.Fatal("the certificate changed without a signal")
	}

	sighup <- syscall.SIGHUP
	waitFor(t, "reload log line", func() bool {
		return strings.Contains(r.logs.String(), `"msg":"certificate reloaded"`)
	})
	if !bytes.Equal(servedCert(t, addr), newDER) {
		t.Error("the listener does not serve the new certificate after SIGHUP")
	}
	r.stop(t)
}

// A listener that dies at runtime ends run with an error (exit status 1),
// after the rest has been shut down, so an orchestrator restarts the process.
func TestRunExitsWhenListenerDies(t *testing.T) {
	failed := make(chan error, 1)
	orig := serverFailed
	serverFailed = func(*smtpd.Server) <-chan error { return failed }
	t.Cleanup(func() { serverFailed = orig })

	r := startRun(t, map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION": "",
		"SMTP_BRIDGE_LISTEN_PLAIN":      "127.0.0.1:0",
		"SMTP_BRIDGE_METRICS_LISTEN":    "127.0.0.1:0",
	})
	var addr string
	waitFor(t, "start-up line", func() bool {
		addr = addrFromLog(r.logs.String(), "SMTP listener started", "plain")
		return strings.Contains(r.logs.String(), `"msg":"smtp-bridge started"`)
	})
	failed <- errors.New("plain listener: accept failed")
	r.stopped = true
	select {
	case err := <-r.done:
		if err == nil {
			t.Fatal("run returned nil after a listener died, want an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after a listener died")
	}
	if !strings.Contains(r.logs.String(), `"msg":"stopped"`) {
		t.Errorf("no orderly shutdown in the logs:\n%s", r.logs.String())
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Error("the other listeners are still open")
	}
}

// Without a TLS listener there is no certificate: SIGHUP says so instead of
// claiming a reload.
func TestRunSIGHUPWithoutTLS(t *testing.T) {
	sighup := make(chan os.Signal, 1)
	r := startRunSignals(t, map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION": "",
		"SMTP_BRIDGE_LISTEN_PLAIN":      "127.0.0.1:0",
		"SMTP_BRIDGE_METRICS_LISTEN":    "",
	}, sighup)
	waitFor(t, "start-up line", func() bool {
		return strings.Contains(r.logs.String(), `"msg":"smtp-bridge started"`)
	})
	sighup <- syscall.SIGHUP
	waitFor(t, "SIGHUP log line", func() bool {
		return strings.Contains(r.logs.String(), `"msg":"SIGHUP: no TLS listener, no certificate to reload"`)
	})
	if strings.Contains(r.logs.String(), `"msg":"certificate reloaded"`) {
		t.Error("certificate reported as reloaded without a TLS listener")
	}
	r.stop(t)
}

func TestRunReadyzFailsDuringGraceWhileSendFinishes(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	doRelease := func() { releaseOnce.Do(func() { close(release) }) }
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"message_id":"grace-1","status":"pending"}`)
	}))
	defer provider.Close()
	defer doRelease()

	r := startRun(t, map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION":  "",
		"SMTP_BRIDGE_LISTEN_PLAIN":       "127.0.0.1:0",
		"SMTP_BRIDGE_METRICS_LISTEN":     "127.0.0.1:0",
		"SMTP_BRIDGE_SHUTDOWN_GRACE":     "30s",
		"SMTP_BRIDGE_LETTERMINT_API_URL": provider.URL + "/v1",
	})
	var addr, metricsAddr string
	waitFor(t, "listeners", func() bool {
		addr = addrFromLog(r.logs.String(), "SMTP listener started", "plain")
		metricsAddr = addrFromLog(r.logs.String(), "metrics listener started", "")
		return addr != "" && metricsAddr != ""
	})
	waitFor(t, "readiness", func() bool {
		code, _ := get(t, "http://"+metricsAddr+"/readyz")
		return code == http.StatusOK
	})

	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Auth(sasl.NewPlainClient("", "lettermint", "lm_testtoken123")); err != nil {
		t.Fatalf("auth: %v", err)
	}
	if err := c.Mail("sender@example.org", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Rcpt("rcpt@example.com", nil); err != nil {
		t.Fatal(err)
	}
	w, err := c.Data()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprint(w, "From: sender@example.org\r\nTo: rcpt@example.com\r\nSubject: Hi\r\n\r\nHello\r\n")
	type reply struct {
		resp *smtp.DataResponse
		err  error
	}
	replied := make(chan reply, 1)
	go func() {
		resp, err := w.CloseWithResponse()
		replied <- reply{resp, err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the provider did not receive the request")
	}

	r.cancel() // shutdown begins while the send is in flight
	waitFor(t, "readyz 503 during the grace period", func() bool {
		code, _ := get(t, "http://"+metricsAddr+"/readyz")
		return code == http.StatusServiceUnavailable
	})
	select {
	case rep := <-replied:
		t.Fatalf("the send was answered before the provider finished: %+v", rep)
	default:
	}

	doRelease()
	select {
	case rep := <-replied:
		if rep.err != nil {
			t.Fatalf("data: %v", rep.err)
		}
		if !strings.Contains(rep.resp.StatusText, "id=grace-1") {
			t.Errorf("reply text = %q, want the acceptance with id=grace-1", rep.resp.StatusText)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no reply after the provider finished")
	}
	_ = c.Close() // an idle connection does not delay the exit
	r.stop(t)
}
