package lettermint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
)

const testToken = "lm_testtokenABC123"

func testBackend(t *testing.T, url string, mod func(*config.LettermintConfig), client *http.Client) (*Backend, bridge.Credential) {
	t.Helper()
	cfg := defaultCfg()
	cfg.APIURL = url + "/v1"
	cfg.APITimeout = 5 * time.Second
	if mod != nil {
		mod(&cfg)
	}
	b := New(cfg, client)
	cred, err := b.Authenticate("lettermint", testToken)
	if err != nil {
		t.Fatal(err)
	}
	return b, cred
}

func reply(status int, body string, hdr ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for pair := range slices.Chunk(hdr, 2) {
			w.Header().Set(pair[0], pair[1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func asBridgeError(t *testing.T, err error) *bridge.Error {
	t.Helper()
	var be *bridge.Error
	if !errors.As(err, &be) {
		t.Fatalf("not a *bridge.Error: %v", err)
	}
	return be
}

func TestSendSuccess(t *testing.T) {
	var gotBody []byte
	var gotReq *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReq = r
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"message_id":"m1","status":"pending"}`)
	}))
	defer srv.Close()
	b, cred := testBackend(t, srv.URL, nil, srv.Client())
	msg := base(func(m *bridge.Message) { m.HTML = str("<b>&</b>") })
	res, err := b.Send(context.Background(), cred, msg)
	if err != nil {
		t.Fatal(err)
	}
	if res.MessageID != "m1" || res.Status != 202 {
		t.Fatalf("result %+v", res)
	}
	if gotReq.Method != http.MethodPost || gotReq.URL.Path != "/v1/send" {
		t.Fatalf("request %s %s", gotReq.Method, gotReq.URL.Path)
	}
	if ct := gotReq.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	if !strings.Contains(string(gotBody), `<b>&</b>`) {
		t.Fatalf("html escaped on the wire: %s", gotBody)
	}
	if gotReq.Header.Get("x-lettermint-token") != testToken {
		t.Fatal("token header missing")
	}
	if gotReq.Header.Get("Idempotency-Key") == "" {
		t.Fatal("idempotency key missing")
	}
}

func TestSendSuccessWithoutReadableID(t *testing.T) {
	cases := []struct {
		name   string
		status int
		h      http.HandlerFunc
	}{
		{"empty object", 200, reply(200, `{}`)},
		{"not json", 202, reply(202, "not json")},
		{"empty body", 202, reply(202, "")},
		{"cut off", 202, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(202)
			_, _ = io.WriteString(w, `{"message`)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.h)
			defer srv.Close()
			b, cred := testBackend(t, srv.URL, nil, srv.Client())
			res, err := b.Send(context.Background(), cred, base(nil))
			if err != nil {
				t.Fatal(err)
			}
			if res.MessageID != "" || res.Status != c.status {
				t.Fatalf("result %+v", res)
			}
		})
	}
}

// An error status whose body cannot be read (declared longer than sent, then
// closed) is classified from the recorded status, not as unreachable. 409
// needs its body to tell the class, so it stays temporary, with its status.
func TestSendErrorStatusWithUnreadableBody(t *testing.T) {
	cases := []struct {
		status int
		class  bridge.Class
		text   string
	}{
		{401, bridge.ClassAuthRejected, "Lettermint rejected the token"},
		{403, bridge.ClassNotPermitted, "Not permitted"},
		{409, bridge.ClassUnreachable, "Upstream unreachable"},
		{413, bridge.ClassTooLarge, "Message too large for Lettermint"},
		{422, bridge.ClassInvalidMessage, "Message refused as invalid by Lettermint"},
		{429, bridge.ClassRateLimited, "Rate limited, retry later"},
		{500, bridge.ClassUnavailable, "Lettermint temporarily unavailable"},
	}
	for _, c := range cases {
		t.Run(strconv.Itoa(c.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, `{"message`)
			}))
			defer srv.Close()
			b, cred := testBackend(t, srv.URL, nil, srv.Client())
			_, err := b.Send(context.Background(), cred, base(nil))
			be := asBridgeError(t, err)
			if be.Class != c.class || be.Text != c.text || be.Status != c.status {
				t.Errorf("got class %v text %q status %d, want %v %q %d", be.Class, be.Text, be.Status, c.class, c.text, c.status)
			}
			if be.Cause == nil {
				t.Error("cause of the failed body read not kept")
			}
		})
	}
}

// The cause of an unreadable body may quote what the provider sent (here a
// malformed chunked trailer line): it is capped and keeps no token.
func TestSendCauseCapped(t *testing.T) {
	trailer := strings.Repeat("x", 500) + testToken + strings.Repeat("y", 482) // 1000, no colon
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 403 Forbidden\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n" +
			"2\r\n{}\r\n0\r\n" + trailer + "\r\n\r\n")
		_ = buf.Flush()
	}))
	defer srv.Close()
	b, cred := testBackend(t, srv.URL, nil, srv.Client())
	_, err := b.Send(context.Background(), cred, base(nil))
	be := asBridgeError(t, err)
	if be.Cause == nil {
		t.Fatalf("no cause: %+v", be)
	}
	if c := be.Cause.Error(); utf8.RuneCountInString(c) > 200 || strings.Contains(c, testToken) {
		t.Errorf("cause of %d characters: %.80q", utf8.RuneCountInString(c), c)
	}
}

type countingTransport struct {
	next http.RoundTripper
	read atomic.Int64
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(r)
	if err == nil {
		resp.Body = &countingBody{ReadCloser: resp.Body, n: &c.read}
	}
	return resp, err
}

type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestSendLimitsResponseBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(202)
		chunk := []byte(strings.Repeat("x", 64*1024))
		for range 80 { // 5 MiB
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	ct := &countingTransport{next: srv.Client().Transport}
	b, cred := testBackend(t, srv.URL, nil, &http.Client{Transport: ct})
	res, err := b.Send(context.Background(), cred, base(nil))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 202 || res.MessageID != "" {
		t.Fatalf("result %+v", res)
	}
	if got := ct.read.Load(); got > 1<<20+32*1024 {
		t.Fatalf("read %d bytes of the response", got)
	}
}

func TestSendDoesNotChangeCallersClient(t *testing.T) {
	c := &http.Client{}
	New(config.LettermintConfig{}, c)
	if c.Transport != nil {
		t.Fatal("caller's client changed")
	}
}

func TestSendErrors(t *testing.T) {
	html := "<html><body>oops</body></html>"
	type row struct {
		name   string
		h      http.HandlerFunc
		class  bridge.Class
		text   string // exact, or prefix when prefix is set
		prefix bool
		status int
		code   string
		reason string
		fields []string
		retry  string
	}
	rows := []row{
		{name: "401", h: reply(401, `{"message":"Unauthenticated."}`), class: bridge.ClassAuthRejected, text: "Lettermint rejected the token", status: 401},
		{name: "401 html", h: reply(401, html), class: bridge.ClassAuthRejected, text: "Lettermint rejected the token", status: 401},
		{name: "403", h: reply(403, `{"error":{"code":"FEATURE_NOT_AVAILABLE","message":"Sandbox not available"}}`), class: bridge.ClassNotPermitted, text: "Not permitted: Sandbox not available", status: 403, code: "FEATURE_NOT_AVAILABLE"},
		{name: "403 html", h: reply(403, html), class: bridge.ClassNotPermitted, text: "Not permitted: Forbidden", status: 403},
		{name: "409 concurrent", h: reply(409, `{"error":{"code":"CONFLICT","message":"in flight","details":{"reason":"concurrent_idempotent_requests"}}}`), class: bridge.ClassDuplicateInProgress, text: "Duplicate in progress, retry later", status: 409, code: "CONFLICT", reason: "concurrent_idempotent_requests"},
		{name: "409 invalid", h: reply(409, `{"error":{"code":"CONFLICT","message":"different body","details":{"reason":"invalid_idempotent_request"}}}`), class: bridge.ClassDuplicateRefused, text: "Duplicate refused, an earlier attempt may have been sent: ", prefix: true, status: 409, code: "CONFLICT", reason: "invalid_idempotent_request"},
		{name: "409 no details", h: reply(409, `{"message":"x"}`), class: bridge.ClassDuplicateRefused, text: "Duplicate refused, an earlier attempt may have been sent: ", prefix: true, status: 409},
		{name: "413", h: reply(413, `{"message":"too big"}`), class: bridge.ClassTooLarge, text: "Message too large for Lettermint", status: 413},
		{name: "413 html", h: reply(413, html), class: bridge.ClassTooLarge, text: "Message too large for Lettermint", status: 413},
		{name: "422", h: reply(422, `{"message":"The to field is invalid.","errors":{"to.0":["bad@ is not valid"],"cc.0":["also bad"]}}`), class: bridge.ClassInvalidMessage, text: "The to field is invalid.", prefix: true, status: 422, fields: []string{"cc.0", "to.0"}},
		{name: "429", h: reply(429, `{"message":"slow down"}`, "Retry-After", "30"), class: bridge.ClassRateLimited, text: "Rate limited, retry later", status: 429, retry: "30"},
		{name: "429 no header", h: reply(429, `{}`), class: bridge.ClassRateLimited, text: "Rate limited, retry later", status: 429},
		{name: "500", h: reply(500, `{"message":"boom"}`), class: bridge.ClassUnavailable, text: "Lettermint temporarily unavailable", status: 500},
		{name: "503", h: reply(503, ``), class: bridge.ClassUnavailable, text: "Lettermint temporarily unavailable", status: 503},
		{name: "502 html", h: reply(502, html), class: bridge.ClassUnavailable, text: "Lettermint temporarily unavailable", status: 502},
		{name: "418", h: reply(418, `{"message":"teapot"}`), class: bridge.ClassUnavailable, text: "Lettermint temporarily unavailable", status: 418},
		{name: "418 html", h: reply(418, html), class: bridge.ClassUnavailable, text: "Lettermint temporarily unavailable", status: 418},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			srv := httptest.NewServer(r.h)
			defer srv.Close()
			b, cred := testBackend(t, srv.URL, nil, srv.Client())
			res, err := b.Send(context.Background(), cred, base(nil))
			be := asBridgeError(t, err)
			if res.Status != 0 && res.Status != r.status {
				t.Errorf("result %+v", res)
			}
			if be.Class != r.class {
				t.Errorf("class %v want %v", be.Class, r.class)
			}
			if r.prefix {
				if !strings.HasPrefix(be.Text, r.text) {
					t.Errorf("text %q", be.Text)
				}
			} else if be.Text != r.text {
				t.Errorf("text %q want %q", be.Text, r.text)
			}
			if be.Status != r.status || be.Code != r.code || be.Reason != r.reason || be.RetryAfter != r.retry {
				t.Errorf("fields %+v", be)
			}
			if !slices.Equal(be.Fields, r.fields) {
				t.Errorf("Fields %v want %v", be.Fields, r.fields)
			}
			if strings.Contains(be.Text, testToken) || strings.Contains(be.Error(), testToken) {
				t.Error("token leaked")
			}
		})
	}
}

func TestSendValidationAppendsFirstFieldMessage(t *testing.T) {
	for range 20 { // map order must not matter
		srv := httptest.NewServer(reply(422, `{"message":"The to field is invalid.","errors":{"to.0":["bad@ is not valid"],"cc.0":["also bad"]}}`))
		b, cred := testBackend(t, srv.URL, nil, srv.Client())
		_, err := b.Send(context.Background(), cred, base(nil))
		srv.Close()
		be := asBridgeError(t, err)
		if !strings.Contains(be.Text, "The to field is invalid.") || !strings.Contains(be.Text, "also bad") || strings.Contains(be.Text, "bad@") {
			t.Fatalf("text %q", be.Text)
		}
	}
}

func TestSendRedirectNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(reply(302, "", "Location", other.URL+"/v1/send"))
	defer srv.Close()
	b, cred := testBackend(t, srv.URL, nil, srv.Client())
	_, err := b.Send(context.Background(), cred, base(nil))
	be := asBridgeError(t, err)
	if be.Class != bridge.ClassUnavailable || be.Status != 302 || be.Text != "Lettermint temporarily unavailable" {
		t.Fatalf("%+v", be)
	}
	if hits.Load() != 0 {
		t.Fatal("redirect followed")
	}
}

func TestSendClientValidation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer srv.Close()
	b, cred := testBackend(t, srv.URL, nil, srv.Client())
	msg := base(func(m *bridge.Message) {
		m.Headers = hdr("X-LM-Tags", strings.Repeat("n", 40)+"=v")
	})
	_, err := b.Send(context.Background(), cred, msg)
	be := asBridgeError(t, err)
	if be.Class != bridge.ClassInvalidMessage || be.Status != 0 || be.Text == "" {
		t.Fatalf("%+v", be)
	}
	if hits.Load() != 0 {
		t.Fatal("request sent")
	}
}

func TestSendMappingError(t *testing.T) {
	b, cred := testBackend(t, "http://127.0.0.1:1", nil, nil)
	msg := base(func(m *bridge.Message) { m.Text = nil })
	res, err := b.Send(context.Background(), cred, msg)
	be := asBridgeError(t, err)
	if be.Class != bridge.ClassInvalidMessage || res.Status != 0 {
		t.Fatalf("%+v %+v", be, res)
	}
}

func TestSendUnreachable(t *testing.T) {
	t.Run("closed server", func(t *testing.T) {
		srv := httptest.NewServer(reply(202, `{}`))
		b, cred := testBackend(t, srv.URL, nil, srv.Client())
		srv.Close()
		_, err := b.Send(context.Background(), cred, base(nil))
		be := asBridgeError(t, err)
		if be.Class != bridge.ClassUnreachable || be.Text != "Upstream unreachable" || be.Status != 0 {
			t.Fatalf("%+v", be)
		}
		if strings.Contains(be.Error(), "127.0.0.1") {
			t.Fatalf("address in Error(): %v", be)
		}
		// The transport error is kept for the log, outside the reply text.
		if be.Cause == nil || !strings.Contains(be.Cause.Error(), "127.0.0.1") {
			t.Fatalf("Cause = %v, want the transport error", be.Cause)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		defer srv.Close()
		b, cred := testBackend(t, srv.URL, func(c *config.LettermintConfig) { c.APITimeout = 50 * time.Millisecond }, srv.Client())
		_, err := b.Send(context.Background(), cred, base(nil))
		be := asBridgeError(t, err)
		if be.Class != bridge.ClassUnreachable || be.Text != "Upstream unreachable" {
			t.Fatalf("%+v", be)
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		srv := httptest.NewServer(reply(202, `{}`))
		defer srv.Close()
		b, cred := testBackend(t, srv.URL, nil, srv.Client())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := b.Send(ctx, cred, base(nil))
		if be := asBridgeError(t, err); be.Class != bridge.ClassUnreachable {
			t.Fatalf("%+v", be)
		}
	})
}

// A request without an idempotency key is sent at most once. Go's transport
// replays a replayable request that failed on a reused connection, so the
// first send succeeds and leaves its connection idle; the second runs on it
// and the server drops the connection after reading the request.
func TestSendOneAttempt(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := count.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if n == 1 {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"message_id":"m1","status":"pending"}`)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()
	b, cred := testBackend(t, srv.URL, func(c *config.LettermintConfig) { c.AutoIdempotency = false }, srv.Client())
	if _, err := b.Send(context.Background(), cred, base(nil)); err != nil {
		t.Fatalf("first send: %v", err)
	}
	_, err := b.Send(context.Background(), cred, base(nil))
	be := asBridgeError(t, err)
	if be.Class != bridge.ClassUnreachable {
		t.Fatalf("%+v", be)
	}
	if n := count.Load(); n != 2 {
		t.Fatalf("%d requests, want 2 (one per send)", n)
	}
}

func TestErrorTextHasNoToken(t *testing.T) {
	// The server echoes the token in every part of its answer; it must not reach Text or Error().
	echo := `{"message":"` + testToken + `","errors":{"f":["` + testToken + `"]},"error":{"code":"` + testToken + `","message":"` + testToken + `","details":{"reason":"` + testToken + `"}}}`
	for _, status := range []int{401, 403, 409, 413, 422, 429, 500, 502, 418, 302} {
		srv := httptest.NewServer(reply(status, echo))
		b, cred := testBackend(t, srv.URL, nil, srv.Client())
		_, err := b.Send(context.Background(), cred, base(nil))
		srv.Close()
		be := asBridgeError(t, err)
		if strings.Contains(be.Text, testToken) || strings.Contains(be.Error(), testToken) {
			t.Errorf("%d: token leaked", status)
		}
		// Code and Reason are logged.
		if strings.Contains(be.Code, testToken) || strings.Contains(be.Reason, testToken) {
			t.Errorf("%d: token leaked into code %q or reason %q", status, be.Code, be.Reason)
		}
	}
	// The message id is logged and goes into the reply.
	srv := httptest.NewServer(reply(202, `{"message_id":"id-`+testToken+`","status":"pending"}`))
	b, cred := testBackend(t, srv.URL, nil, srv.Client())
	res, err := b.Send(context.Background(), cred, base(nil))
	srv.Close()
	if err != nil {
		t.Fatal(err)
	}
	if res.MessageID != "id-[token]" {
		t.Errorf("message id %q, want the token replaced", res.MessageID)
	}
	// Connection error: the SDK's message may name the address, never the token.
	srv = httptest.NewServer(reply(202, `{}`))
	b, cred = testBackend(t, srv.URL, nil, srv.Client())
	srv.Close()
	_, err = b.Send(context.Background(), cred, base(nil))
	be := asBridgeError(t, err)
	if strings.Contains(be.Text, testToken) || strings.Contains(be.Error(), testToken) {
		t.Error("token leaked")
	}
	// A transport error that quotes the token: the logged cause shows [token].
	b, cred = testBackend(t, "http://127.0.0.1:1", nil, &http.Client{Transport: failingTransport{}})
	_, err = b.Send(context.Background(), cred, base(nil))
	be = asBridgeError(t, err)
	if be.Class != bridge.ClassUnreachable || be.Cause == nil {
		t.Fatalf("%+v", be)
	}
	if c := be.Cause.Error(); strings.Contains(c, testToken) || !strings.Contains(c, "[token]") {
		t.Errorf("cause %q", c)
	}
}

// failingTransport fails every request with an error that quotes the token.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("proxy refused the request for " + testToken)
}

// Provider-supplied values that are logged are capped at 200 characters.
func TestProviderValuesCapped(t *testing.T) {
	long := strings.Repeat("ü", 300)
	srv := httptest.NewServer(reply(409, `{"error":{"code":"`+long+`","message":"m","details":{"reason":"`+long+`"}}}`))
	defer srv.Close()
	b, cred := testBackend(t, srv.URL, nil, srv.Client())
	_, err := b.Send(context.Background(), cred, base(nil))
	be := asBridgeError(t, err)
	if n := utf8.RuneCountInString(be.Code); n != 200 || !utf8.ValidString(be.Code) {
		t.Errorf("code has %d characters, want 200", n)
	}
	if n := utf8.RuneCountInString(be.Reason); n != 200 || !utf8.ValidString(be.Reason) {
		t.Errorf("reason has %d characters, want 200", n)
	}

	ok := httptest.NewServer(reply(202, `{"message_id":"`+long+`","status":"pending"}`))
	defer ok.Close()
	b, cred = testBackend(t, ok.URL, nil, ok.Client())
	res, err := b.Send(context.Background(), cred, base(nil))
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(res.MessageID); n != 200 {
		t.Errorf("message id has %d characters, want 200", n)
	}
}

// The names of failing fields from a 422 are logged: they get the token
// replacement and the length cap, and at most 20 are kept (sorted, then cut).
func TestProviderFieldNamesSafe(t *testing.T) {
	long := strings.Repeat("k", 500)
	srv := httptest.NewServer(reply(422, `{"message":"m","errors":{"a.`+testToken+`":["x"],"`+long+`":["y"]}}`))
	defer srv.Close()
	b, cred := testBackend(t, srv.URL, nil, srv.Client())
	_, err := b.Send(context.Background(), cred, base(nil))
	be := asBridgeError(t, err)
	if want := []string{"a.[token]", strings.Repeat("k", 200)}; !slices.Equal(be.Fields, want) {
		t.Errorf("fields %q, want %q", be.Fields, want)
	}

	var keys []string
	for i := range 30 {
		keys = append(keys, fmt.Sprintf(`"f%02d":["x"]`, i))
	}
	many := httptest.NewServer(reply(422, `{"message":"m","errors":{`+strings.Join(keys, ",")+`}}`))
	defer many.Close()
	b, cred = testBackend(t, many.URL, nil, many.Client())
	_, err = b.Send(context.Background(), cred, base(nil))
	be = asBridgeError(t, err)
	if len(be.Fields) != 20 || be.Fields[0] != "f00" || be.Fields[19] != "f19" {
		t.Errorf("fields %q, want f00..f19", be.Fields)
	}
}

func TestConnectionReuse(t *testing.T) {
	var mu sync.Mutex
	conns := map[net.Conn]bool{}
	srv := httptest.NewUnstartedServer(reply(202, `{"message_id":"m","status":"pending"}`))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			mu.Lock()
			conns[c] = true
			mu.Unlock()
		}
	}
	srv.Start()
	defer srv.Close()
	b, _ := testBackend(t, srv.URL, nil, srv.Client())
	for _, token := range []string{"lm_firsttoken", "lm_secondtoken"} {
		cred, err := b.Authenticate("lettermint", token)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.Send(context.Background(), cred, base(func(m *bridge.Message) { m.Hash[0]++ })); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(conns) != 1 {
		t.Fatalf("%d connections", len(conns))
	}
}
