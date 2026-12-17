// Package e2e drives the whole bridge (real SMTP server, real Lettermint
// backend and SDK) with a real SMTP client against a stub Lettermint API.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/wetransform-os/smtp-bridge/internal/backend"
	"github.com/wetransform-os/smtp-bridge/internal/config"
	"github.com/wetransform-os/smtp-bridge/internal/observability"
	"github.com/wetransform-os/smtp-bridge/internal/smtpd"
	"github.com/wetransform-os/smtp-bridge/internal/testutil"
)

const (
	token    = "lm_testtoken123"
	username = "lettermint"
)

// syncBuffer is a log sink that is safe to read while the bridge writes.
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

// bridgeEnv is a running bridge: the real SMTP server and backend, a metrics
// endpoint, and the addresses to connect to.
type bridgeEnv struct {
	sub, tls string // "" when the listener is off
	metrics  string // base URL of the metrics server
	pool     *x509.CertPool
	logs     *syncBuffer
}

// startBridge wires the components as main does. env overrides the defaults:
// submission and implicit TLS listeners on free loopback ports, debug logs.
func startBridge(t *testing.T, apiURL string, env map[string]string, clientOpts ...backend.ClientOption) *bridgeEnv {
	t.Helper()
	certFile, keyFile, pool := testutil.NewCert(t)
	vars := map[string]string{
		"SMTP_BRIDGE_LISTEN_SUBMISSION":  "127.0.0.1:0",
		"SMTP_BRIDGE_LISTEN_TLS":         "127.0.0.1:0",
		"SMTP_BRIDGE_LISTEN_PLAIN":       "",
		"SMTP_BRIDGE_METRICS_LISTEN":     "",
		"SMTP_BRIDGE_TLS_CERT_FILE":      certFile,
		"SMTP_BRIDGE_TLS_KEY_FILE":       keyFile,
		"SMTP_BRIDGE_HOSTNAME":           "localhost",
		"SMTP_BRIDGE_LOG_LEVEL":          "debug",
		"SMTP_BRIDGE_SHUTDOWN_GRACE":     "5s",
		"SMTP_BRIDGE_LETTERMINT_API_URL": apiURL,
	}
	for k, v := range env {
		vars[k] = v
	}
	cfg, err := config.Load(
		func(k string) string { return vars[k] },
		func(k string) (string, bool) { v, ok := vars[k]; return v, ok },
	)
	if err != nil {
		t.Fatalf("config: %v", err)
	}

	logs := &syncBuffer{}
	log := observability.NewLogger(logs, cfg.LogLevel)
	reg := prometheus.NewRegistry()
	metrics := observability.NewMetrics(reg)
	health := &observability.Health{}

	client, err := backend.NewHTTPClient(cfg, clientOpts...)
	if err != nil {
		t.Fatalf("http client: %v", err)
	}
	be, err := backend.New(cfg, client)
	if err != nil {
		t.Fatalf("backend: %v", err)
	}
	srv, err := smtpd.New(cfg, be, log, metrics, health)
	if err != nil {
		t.Fatalf("server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	ms := httptest.NewServer(observability.NewHandler(health, reg))
	t.Cleanup(ms.Close)

	sub, tlsAddr, _ := srv.Addrs()
	b := &bridgeEnv{metrics: ms.URL, pool: pool, logs: logs}
	if sub != nil {
		b.sub = sub.String()
	}
	if tlsAddr != nil {
		b.tls = tlsAddr.String()
	}
	return b
}

func (b *bridgeEnv) tlsConfig() *tls.Config {
	return &tls.Config{RootCAs: b.pool, MinVersion: tls.VersionTLS12}
}

// dialSubmission connects to the submission listener and upgrades with STARTTLS.
func (b *bridgeEnv) dialSubmission(t *testing.T) *smtp.Client {
	t.Helper()
	c, err := smtp.DialStartTLS(b.sub, b.tlsConfig())
	if err != nil {
		t.Fatalf("dial submission: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dialAuthed is dialSubmission followed by AUTH with the test token.
func (b *bridgeEnv) dialAuthed(t *testing.T) *smtp.Client {
	t.Helper()
	c := b.dialSubmission(t)
	if err := c.Auth(sasl.NewPlainClient("", username, token)); err != nil {
		t.Fatalf("auth: %v", err)
	}
	return c
}

// outcome is the SMTP reply that ended a transaction.
type outcome struct {
	code int
	enh  smtp.EnhancedCode
	text string
}

func (o outcome) String() string {
	return fmt.Sprintf("%d %d.%d.%d %s", o.code, o.enh[0], o.enh[1], o.enh[2], o.text)
}

// fromErr turns a client error into the reply it carries.
func fromErr(t *testing.T, err error) outcome {
	t.Helper()
	var se *smtp.SMTPError
	if !errors.As(err, &se) {
		t.Fatalf("not an SMTP reply: %v", err)
	}
	return outcome{code: se.Code, enh: se.EnhancedCode, text: se.Message}
}

// send runs one transaction and returns the reply to the end of DATA, or to
// the first command that was refused. A success is code 250 with the reply text.
func send(t *testing.T, c *smtp.Client, from string, rcpts []string, data string) outcome {
	t.Helper()
	out, err := trySend(c, from, rcpts, data)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// trySend is send for use outside the test goroutine: it returns an error
// where send would fail the test.
func trySend(c *smtp.Client, from string, rcpts []string, data string) (outcome, error) {
	reply := func(err error) (outcome, error) {
		var se *smtp.SMTPError
		if !errors.As(err, &se) {
			return outcome{}, fmt.Errorf("not an SMTP reply: %w", err)
		}
		return outcome{code: se.Code, enh: se.EnhancedCode, text: se.Message}, nil
	}
	if err := c.Mail(from, nil); err != nil {
		return reply(err)
	}
	for _, r := range rcpts {
		if err := c.Rcpt(r, nil); err != nil {
			return reply(err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return reply(err)
	}
	if _, err := io.WriteString(w, data); err != nil {
		return outcome{}, fmt.Errorf("write data: %w", err)
	}
	resp, err := w.CloseWithResponse()
	if err != nil {
		return reply(err)
	}
	return outcome{code: 250, text: resp.StatusText}, nil
}

func (o outcome) expect(t *testing.T, code int, enh smtp.EnhancedCode) {
	t.Helper()
	if o.code != code || o.enh != enh {
		t.Errorf("reply = %s, want %d %d.%d.%d", o, code, enh[0], enh[1], enh[2])
	}
}

// message builds a simple message with CRLF line ends.
func message(subject, to, body string) string {
	return "From: Sender <sender@example.org>\r\n" +
		"To: " + to + "\r\n" +
		"Subject: " + subject + "\r\n" +
		"\r\n" + body + "\r\n"
}

func httpGet(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec,noctx // local test server
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestSendThroughBridge(t *testing.T) {
	st := newStub(t, false, nil)
	b := startBridge(t, st.apiURL(), nil)
	c := b.dialAuthed(t)

	raw, err := os.ReadFile("../../testdata/nested.eml")
	if err != nil {
		t.Fatal(err)
	}
	data := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n", "\r\n")
	data = strings.Replace(data, "To: bob@example.com\r\n", "To: bob@example.com\r\nCc: carol@example.com\r\n", 1)

	out := send(t, c, "alice@example.org",
		[]string{"bob@example.com", "carol@example.com", "dave@example.com"}, data)
	if out.code != 250 || !strings.Contains(out.text, "id=msg-1") {
		t.Fatalf("reply = %s, want 250 carrying the stub message id\n%s", out, b.logs.String())
	}

	reqs := st.requests()
	if len(reqs) != 1 {
		t.Fatalf("stub got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Method != http.MethodPost {
		t.Errorf("method = %s, want POST", r.Method)
	}
	if got := r.Header.Get("x-lettermint-token"); got != token {
		t.Errorf("token header = %q, want the submitted token", got)
	}
	if k := r.Header.Get("Idempotency-Key"); !strings.HasPrefix(k, "sb-") {
		t.Errorf("Idempotency-Key = %q, want prefix sb-", k)
	}
	p := r.payload(t)
	if p.From != "alice@example.org" {
		t.Errorf("from = %q", p.From)
	}
	if len(p.To) != 1 || p.To[0] != "bob@example.com" {
		t.Errorf("to = %v, want [bob@example.com]", p.To)
	}
	if len(p.CC) != 1 || p.CC[0] != "carol@example.com" {
		t.Errorf("cc = %v, want [carol@example.com]", p.CC)
	}
	if len(p.BCC) != 1 || p.BCC[0] != "dave@example.com" {
		t.Errorf("bcc = %v, want the envelope-only recipient", p.BCC)
	}
	if p.Subject != "Nested" {
		t.Errorf("subject = %q", p.Subject)
	}
	if !strings.Contains(p.Text, "Nested text") {
		t.Errorf("text = %q", p.Text)
	}
	if !strings.Contains(p.HTML, "<p>Nested html") {
		t.Errorf("html = %q", p.HTML)
	}
	if len(p.Attachments) != 2 {
		t.Fatalf("attachments = %d, want 2", len(p.Attachments))
	}
	want := map[string]string{"note.txt": "hello attachment"}
	for _, a := range p.Attachments {
		if content, ok := want[a.Filename]; ok {
			dec, err := base64.StdEncoding.DecodeString(a.Content)
			if err != nil || string(dec) != content {
				t.Errorf("attachment %s content = %q (%v), want %q", a.Filename, dec, err, content)
			}
		}
	}
	if p.Attachments[0].ContentID != "logo@example.org" && p.Attachments[1].ContentID != "logo@example.org" {
		t.Errorf("no attachment carries the inline content id: %+v", p.Attachments)
	}
}

func TestSendOnImplicitTLSListener(t *testing.T) {
	st := newStub(t, false, nil)
	b := startBridge(t, st.apiURL(), nil)
	c, err := smtp.DialTLS(b.tls, b.tlsConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Auth(sasl.NewPlainClient("", username, token)); err != nil {
		t.Fatalf("auth: %v", err)
	}
	out := send(t, c, "sender@example.org", []string{"rcpt@example.com"}, message("Hi", "rcpt@example.com", "Hello"))
	if out.code != 250 || !strings.Contains(out.text, "id=msg-1") {
		t.Errorf("reply = %s, want 250 with the message id", out)
	}
	if n := len(st.requests()); n != 1 {
		t.Errorf("stub got %d requests, want 1", n)
	}
}

func TestRetrySameBytesSameKey(t *testing.T) {
	st := newStub(t, false, nil)
	b := startBridge(t, st.apiURL(), nil)
	c := b.dialAuthed(t)

	rcpts := []string{"rcpt@example.com"}
	data := message("Retry", "rcpt@example.com", "Same bytes")
	first := send(t, c, "sender@example.org", rcpts, data)
	second := send(t, c, "sender@example.org", rcpts, data)
	changed := send(t, c, "sender@example.org", rcpts, strings.Replace(data, "Same bytes", "Same bytez", 1))
	for _, o := range []outcome{first, second, changed} {
		if o.code != 250 {
			t.Fatalf("reply = %s, want 250", o)
		}
	}

	reqs := st.requests()
	if len(reqs) != 3 {
		t.Fatalf("stub got %d requests, want 3", len(reqs))
	}
	k := func(i int) string { return reqs[i].Header.Get("Idempotency-Key") }
	if k(0) == "" || k(0) != k(1) {
		t.Errorf("keys of identical bytes differ: %q vs %q", k(0), k(1))
	}
	if k(2) == k(0) {
		t.Errorf("a changed byte kept the key %q", k(0))
	}
	// The stub answers a repeated key with the same id, as the provider does:
	// the retry gets the original message id.
	if first.text != second.text {
		t.Errorf("retry reply %q differs from the first %q", second.text, first.text)
	}
}

func TestProviderErrors(t *testing.T) {
	cases := []struct {
		name  string
		reply reply
		code  int
		enh   smtp.EnhancedCode
	}{
		{"401", reply{status: 401, body: `{"message":"Unauthenticated."}`}, 535, smtp.EnhancedCode{5, 7, 8}},
		{"422", reply{status: 422, body: `{"message":"The to field is invalid.","errors":{"to.0":["bad"]}}`}, 550, smtp.EnhancedCode{5, 6, 0}},
		{"429", reply{status: 429, body: `{"message":"slow down"}`, headers: map[string]string{"Retry-After": "30"}}, 451, smtp.EnhancedCode{4, 7, 1}},
		{"500", reply{status: 500, body: `{"message":"boom"}`}, 451, smtp.EnhancedCode{4, 3, 0}},
		{"409 concurrent", reply{status: 409, body: `{"error":{"code":"CONFLICT","message":"in flight","details":{"reason":"concurrent_idempotent_requests"}}}`}, 451, smtp.EnhancedCode{4, 7, 0}},
		{"409 invalid", reply{status: 409, body: `{"error":{"code":"CONFLICT","message":"different body","details":{"reason":"invalid_idempotent_request"}}}`}, 550, smtp.EnhancedCode{5, 7, 0}},
	}
	script := map[string]reply{}
	for _, tc := range cases {
		script[tc.name] = tc.reply
	}
	st := newStub(t, false, bySubject(t, script))
	b := startBridge(t, st.apiURL(), nil)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := b.dialAuthed(t)
			out := send(t, c, "sender@example.org", []string{"rcpt@example.com"},
				message(tc.name, "rcpt@example.com", "Hello"))
			out.expect(t, tc.code, tc.enh)
		})
	}
}

func TestProviderUnreachable(t *testing.T) {
	st := newStub(t, false, nil)
	b := startBridge(t, st.apiURL(), nil)
	st.Close()

	c := b.dialAuthed(t)
	out := send(t, c, "sender@example.org", []string{"rcpt@example.com"}, message("Hi", "rcpt@example.com", "Hello"))
	out.expect(t, 451, smtp.EnhancedCode{4, 4, 1})
}

func TestAllBccRefused(t *testing.T) {
	st := newStub(t, false, nil)
	b := startBridge(t, st.apiURL(), nil)
	c := b.dialAuthed(t)

	out := send(t, c, "sender@example.org", []string{"a@example.com", "b@example.com"},
		message("Hidden", "undisclosed-recipients:;", "Hello"))
	out.expect(t, 550, smtp.EnhancedCode{5, 6, 0})
	if !strings.Contains(out.text, "Message needs a visible To or Cc recipient") {
		t.Errorf("reply text = %q", out.text)
	}
	if n := len(st.requests()); n != 0 {
		t.Errorf("stub got %d requests, want none", n)
	}
}

// attachmentMessage builds a message whose raw size is about size bytes, with
// a deterministic binary attachment, and returns the attachment bytes.
func attachmentMessage(size int) (raw string, attachment []byte) {
	const head = "From: sender@example.org\r\nTo: rcpt@example.com\r\nSubject: Large\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nSee attachment\r\n" +
		"--b\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"blob.bin\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n"
	const tail = "--b--\r\n"
	// Base64 turns 57 bytes into a 76 character line plus CRLF.
	n := (size - len(head) - len(tail)) / 78 * 57
	attachment = make([]byte, n)
	for i := range attachment {
		attachment[i] = byte(i*7 + i/251)
	}
	var sb strings.Builder
	sb.WriteString(head)
	enc := base64.StdEncoding.EncodeToString(attachment)
	for len(enc) > 76 {
		sb.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	sb.WriteString(enc + "\r\n" + tail)
	return sb.String(), attachment
}

func TestLargeMessage(t *testing.T) {
	const limit = 2 << 20
	st := newStub(t, false, nil)
	b := startBridge(t, st.apiURL(), map[string]string{"SMTP_BRIDGE_MAX_MESSAGE_BYTES": fmt.Sprint(limit)})
	rcpts := []string{"rcpt@example.com"}

	t.Run("under the limit", func(t *testing.T) {
		raw, att := attachmentMessage(1900 * 1024)
		if len(raw) >= limit || len(raw) < 1800*1024 {
			t.Fatalf("test message is %d bytes", len(raw))
		}
		out := send(t, b.dialAuthed(t), "sender@example.org", rcpts, raw)
		if out.code != 250 {
			t.Fatalf("reply = %s, want 250", out)
		}
		reqs := st.requests()
		if len(reqs) != 1 {
			t.Fatalf("stub got %d requests, want 1", len(reqs))
		}
		p := reqs[0].payload(t)
		if len(p.Attachments) != 1 {
			t.Fatalf("attachments = %d, want 1", len(p.Attachments))
		}
		got, err := base64.StdEncoding.DecodeString(p.Attachments[0].Content)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, att) {
			t.Errorf("attachment differs after the round trip (%d bytes, want %d)", len(got), len(att))
		}
	})

	t.Run("over the limit", func(t *testing.T) {
		raw, _ := attachmentMessage(2100 * 1024)
		if len(raw) <= limit {
			t.Fatalf("test message is %d bytes", len(raw))
		}
		out := send(t, b.dialAuthed(t), "sender@example.org", rcpts, raw)
		out.expect(t, 552, smtp.EnhancedCode{5, 3, 4})
		if n := len(st.requests()); n != 1 {
			t.Errorf("stub got %d requests in total, want only the first", n)
		}
	})
}

func TestThroughProxy(t *testing.T) {
	st := newStub(t, true, nil)
	proxy := newConnectProxy(t)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: st.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	b := startBridge(t, st.apiURL(), map[string]string{"SMTP_BRIDGE_CA_BUNDLE": caFile},
		backend.WithProxy(http.ProxyURL(proxy.url(t))))
	c := b.dialAuthed(t)
	out := send(t, c, "sender@example.org", []string{"rcpt@example.com"}, message("Hi", "rcpt@example.com", "Hello"))
	if out.code != 250 || !strings.Contains(out.text, "id=msg-1") {
		t.Fatalf("reply = %s, want 250 with the message id", out)
	}
	if n := proxy.tunnels.Load(); n != 1 {
		t.Errorf("proxy opened %d tunnels, want 1", n)
	}
	proxy.mu.Lock()
	targets := append([]string(nil), proxy.targets...)
	proxy.mu.Unlock()
	if len(targets) != 1 || targets[0] != strings.TrimPrefix(st.URL, "https://") {
		t.Errorf("proxy tunnel targets = %v, want the stub", targets)
	}
	if n := len(st.requests()); n != 1 {
		t.Errorf("stub got %d requests, want 1", n)
	}
}

func TestNoSecretsInLogsOrMetrics(t *testing.T) {
	const (
		hiddenRcpt    = "secret-rcpt@example.org"
		secretSubject = "Secret Subject 4711"
		bodyMarker    = "BODY-MARKER-8c1f"
		senderFull    = "sender-secret@example.org"
	)
	st := newStub(t, false, bySubject(t, map[string]reply{
		"Visible ok": accepted("m-ok"),
		secretSubject: {status: 422, body: `{"message":"Cannot deliver to ` + hiddenRcpt + `","errors":{"subject":["` +
			secretSubject + ` is not allowed"]}}`},
	}))
	b := startBridge(t, st.apiURL(), nil) // log level is debug

	c := b.dialAuthed(t)
	ok := send(t, c, senderFull, []string{"other-rcpt@example.com"}, message("Visible ok", "other-rcpt@example.com", bodyMarker))
	if ok.code != 250 {
		t.Fatalf("success reply = %s", ok)
	}

	rejected := send(t, c, senderFull, []string{hiddenRcpt},
		message(secretSubject, hiddenRcpt, bodyMarker))
	rejected.expect(t, 550, smtp.EnhancedCode{5, 6, 0})
	// The provider's message goes to the app, which needs it to fix the call.
	if !strings.Contains(rejected.text, "Cannot deliver to "+hiddenRcpt) {
		t.Errorf("422 reply %q lacks the provider message", rejected.text)
	}

	// A message that does not parse (no From header).
	parse := send(t, c, senderFull, []string{hiddenRcpt},
		"To: "+hiddenRcpt+"\r\nSubject: "+secretSubject+"\r\n\r\n"+bodyMarker+"\r\n")
	if parse.code < 500 || parse.code >= 600 {
		t.Errorf("parse failure reply = %s, want a 5xx", parse)
	}

	// The provider unreachable: the transport error is logged, the token is not.
	st.Close()
	unreachable := send(t, c, senderFull, []string{hiddenRcpt}, message(secretSubject, hiddenRcpt, bodyMarker))
	unreachable.expect(t, 451, smtp.EnhancedCode{4, 4, 1})

	// A failed AUTH with the token typed as the username.
	c2 := b.dialSubmission(t)
	err := c2.Auth(sasl.NewPlainClient("", token, "wrong-password-7"))
	if err == nil {
		t.Fatal("AUTH with a token as username succeeded")
	}
	fromErr(t, err).expect(t, 535, smtp.EnhancedCode{5, 7, 8})

	logs := b.logs.String()
	metrics := httpGet(t, b.metrics+"/metrics")
	if !strings.Contains(logs, `"msg":"transaction"`) {
		t.Fatalf("no transaction lines in the logs, the check would be vacuous:\n%s", logs)
	}
	if !strings.Contains(logs, `"msg":"provider unreachable"`) {
		t.Fatalf("no unreachable warning in the logs, the check would be vacuous:\n%s", logs)
	}
	if !strings.Contains(metrics, "smtp_bridge_messages_total") {
		t.Fatalf("no message metric, the check would be vacuous")
	}
	for _, secret := range []string{token, "wrong-password-7", hiddenRcpt, "other-rcpt@example.com", secretSubject, bodyMarker, senderFull} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain %q", secret)
		}
		if strings.Contains(metrics, secret) {
			t.Errorf("metrics contain %q", secret)
		}
	}
}

// readLine reads one reply line from a raw connection.
func readLine(t *testing.T, r *bufio.Reader, conn net.Conn) string {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

// tlsRefused asserts that a dial to an implicit TLS address fails and that
// nothing readable came back first.
func tlsRefused(t *testing.T, b *bridgeEnv) {
	t.Helper()
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: b.tlsConfig()}
	conn, err := d.DialContext(context.Background(), "tcp", b.tls)
	if err == nil {
		_ = conn.Close()
		t.Fatal("the TLS dial succeeded, want it refused")
	}
}

func TestSessionLimitAndAllowlistOnSubmission(t *testing.T) {
	st := newStub(t, false, nil)

	t.Run("session limit", func(t *testing.T) {
		b := startBridge(t, st.apiURL(), map[string]string{"SMTP_BRIDGE_MAX_SESSIONS": "1"})
		held := b.dialSubmission(t) // takes the only session
		if err := held.Noop(); err != nil {
			t.Fatal(err)
		}

		conn, err := net.Dial("tcp", b.sub)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if got := readLine(t, bufio.NewReader(conn), conn); got != "421 4.7.0 Too many connections" {
			t.Errorf("greeting = %q, want the 421 4.7.0 refusal", got)
		}
		tlsRefused(t, b)

		// A free session makes the listener usable again.
		_ = held.Close()
		waitUntil(t, "session slot to free up", func() bool {
			conn, err := net.Dial("tcp", b.sub)
			if err != nil {
				return false
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			line, _ := bufio.NewReader(conn).ReadString('\n')
			return strings.HasPrefix(line, "220 ")
		})
	})

	t.Run("allowlist", func(t *testing.T) {
		b := startBridge(t, st.apiURL(), map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": "192.0.2.0/24"})
		conn, err := net.Dial("tcp", b.sub)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if got := readLine(t, bufio.NewReader(conn), conn); got != "554 5.7.1 Access denied" {
			t.Errorf("greeting = %q, want the 554 5.7.1 refusal", got)
		}
		tlsRefused(t, b)
	})
}

// waitUntil polls cond until it holds or five seconds have passed.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRefusalsOverSMTP(t *testing.T) {
	st := newStub(t, false, nil)
	b := startBridge(t, st.apiURL(), map[string]string{"SMTP_BRIDGE_MAX_RECIPIENTS": "2"})

	t.Run("MAIL before AUTH", func(t *testing.T) {
		out := send(t, b.dialSubmission(t), "sender@example.org", []string{"rcpt@example.com"}, "")
		out.expect(t, 530, smtp.EnhancedCode{5, 7, 0})
	})

	t.Run("one recipient too many", func(t *testing.T) {
		c := b.dialAuthed(t)
		out := send(t, c, "sender@example.org",
			[]string{"a@example.com", "b@example.com", "c@example.com"}, "")
		out.expect(t, 452, smtp.EnhancedCode{4, 5, 3})
	})

	t.Run("AUTH before TLS", func(t *testing.T) {
		conn, err := net.Dial("tcp", b.sub)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		r := bufio.NewReader(conn)
		readLine(t, r, conn) // greeting
		_, _ = io.WriteString(conn, "EHLO client.example.org\r\n")
		for {
			if line := readLine(t, r, conn); strings.HasPrefix(line, "250 ") {
				break
			}
		}
		plain := base64.StdEncoding.EncodeToString([]byte("\x00" + username + "\x00" + token))
		_, _ = io.WriteString(conn, "AUTH PLAIN "+plain+"\r\n")
		if got := readLine(t, r, conn); !strings.HasPrefix(got, "523 5.7.10 ") {
			t.Errorf("reply = %q, want 523 5.7.10", got)
		}
	})
	if n := len(st.requests()); n != 0 {
		t.Errorf("stub got %d requests from refused transactions", n)
	}
}

func TestNoFreeMessageSlot(t *testing.T) {
	t.Parallel() // waits out the server's slot wait

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	doRelease := func() { once.Do(func() { close(release) }) }
	st := newStub(t, false, func(n int, _ recorded) reply {
		if n == 1 {
			started <- struct{}{}
			<-release
		}
		return accepted(fmt.Sprintf("slot-%d", n))
	})
	t.Cleanup(doRelease) // runs before the stub closes
	b := startBridge(t, st.apiURL(), map[string]string{"SMTP_BRIDGE_MAX_CONCURRENT_MESSAGES": "1"})

	type result struct {
		out outcome
		err error
	}
	first := make(chan result, 1)
	c1 := b.dialAuthed(t)
	go func() { // t.Fatal must not be called here, so trySend
		out, err := trySend(c1, "sender@example.org", []string{"rcpt@example.com"}, message("One", "rcpt@example.com", "Hello"))
		first <- result{out, err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first send did not reach the provider")
	}

	out := send(t, b.dialAuthed(t), "sender@example.org", []string{"rcpt@example.com"}, message("Two", "rcpt@example.com", "Hello"))
	out.expect(t, 451, smtp.EnhancedCode{4, 3, 1})

	doRelease()
	select {
	case r := <-first:
		if r.err != nil {
			t.Fatalf("first send: %v", r.err)
		}
		if r.out.code != 250 {
			t.Errorf("first send reply = %s, want 250", r.out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first send got no reply")
	}
}
