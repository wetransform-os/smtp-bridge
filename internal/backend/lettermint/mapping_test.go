package lettermint

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
	"github.com/wetransform-os/smtp-bridge/internal/mime"
)

func addr(a string) bridge.Address { return bridge.Address{Addr: a} }

func addrs(a ...string) []bridge.Address {
	var out []bridge.Address
	for _, x := range a {
		out = append(out, addr(x))
	}
	return out
}

func str(s string) *string { return &s }

func hdr(kv ...string) []bridge.Header {
	var out []bridge.Header
	for pair := range slices.Chunk(kv, 2) {
		out = append(out, bridge.Header{Name: pair[0], Value: pair[1]})
	}
	return out
}

// base returns a valid plain message; mod adjusts it.
func base(mod func(*bridge.Message)) *bridge.Message {
	m := &bridge.Message{
		From:    addr("from@example.org"),
		To:      addrs("a@example.org"),
		Subject: "Hello",
		Text:    str("hello world"),
		Hash:    [32]byte{1, 2, 3},
	}
	if mod != nil {
		mod(m)
	}
	return m
}

func defaultCfg() config.LettermintConfig {
	return config.LettermintConfig{PreserveMessageID: true, AutoIdempotency: true}
}

func toJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBuildRequest(t *testing.T) {
	cases := []struct {
		name string
		cfg  func(*config.LettermintConfig)
		msg  *bridge.Message
		want map[string]any // subset of expected keys; nil value = key must be absent
	}{
		{
			name: "to cc bcc",
			msg: base(func(m *bridge.Message) {
				m.From = bridge.Address{Name: "Jane Doe", Addr: "from@example.org"}
				m.To = addrs("a@example.org")
				m.Cc = addrs("b@example.org")
				m.Bcc = addrs("c@example.org")
			}),
			want: map[string]any{
				"from": `"Jane Doe" <from@example.org>`,
				"to":   []any{"a@example.org"}, "cc": []any{"b@example.org"}, "bcc": []any{"c@example.org"},
			},
		},
		{
			name: "non-ASCII display names as UTF-8",
			msg: base(func(m *bridge.Message) {
				m.From = bridge.Address{Name: "Jörg Müller", Addr: "from@example.org"}
				m.To = []bridge.Address{{Name: "Müller, Jörg", Addr: "a@example.org"}}
			}),
			want: map[string]any{
				"from": "Jörg Müller <from@example.org>",
				"to":   []any{`"Müller, Jörg" <a@example.org>`},
			},
		},
		{
			name: "reply to",
			msg:  base(func(m *bridge.Message) { m.ReplyTo = addrs("r@example.org") }),
			want: map[string]any{"reply_to": []any{"r@example.org"}},
		},
		{
			name: "cc promoted",
			msg: base(func(m *bridge.Message) {
				m.To = nil
				m.Cc = addrs("b@example.org", "c@example.org")
			}),
			want: map[string]any{"to": []any{"b@example.org"}, "cc": []any{"c@example.org"}, "bcc": nil},
		},
		{
			name: "single bcc promoted",
			msg: base(func(m *bridge.Message) {
				m.To = nil
				m.Bcc = addrs("d@example.org")
			}),
			want: map[string]any{"to": []any{"d@example.org"}, "bcc": nil, "cc": nil},
		},
		{
			name: "single distinct bcc listed twice promoted",
			msg: base(func(m *bridge.Message) {
				m.To = nil
				m.Bcc = addrs("d@example.org", "D@example.org")
			}),
			want: map[string]any{"to": []any{"d@example.org"}, "bcc": nil},
		},
		{
			name: "empty subject",
			msg:  base(func(m *bridge.Message) { m.Subject = "" }),
			want: map[string]any{"subject": "(no subject)"},
		},
		{
			name: "short text dropped when html present",
			msg: base(func(m *bridge.Message) {
				m.Text = str("ok")
				m.HTML = str("<p>hello</p>")
			}),
			want: map[string]any{"text": nil, "html": "<p>hello</p>"},
		},
		{
			name: "attachments",
			msg: base(func(m *bridge.Message) {
				m.Attachments = []bridge.Attachment{
					{Filename: "logo.png", ContentType: "image/png", ContentID: "logo@example.org", Data: []byte("PNG\x00data")},
					{ContentType: "text/calendar; charset=utf-8; method=REQUEST", Data: []byte("x")},
					{Filename: "n.bin", Data: []byte{}},
				}
			}),
			want: map[string]any{"attachments": []any{
				map[string]any{
					"filename": "logo.png", "content_type": "image/png", "content_id": "logo@example.org",
					"content": base64.StdEncoding.EncodeToString([]byte("PNG\x00data")),
				},
				map[string]any{
					"filename": "attachment-2", "content_type": "text/calendar; charset=utf-8; method=REQUEST",
					"content": base64.StdEncoding.EncodeToString([]byte("x")),
				},
				map[string]any{"filename": "n.bin", "content": ""},
			}},
		},
		{
			name: "attachment numbering counts all attachments",
			msg: base(func(m *bridge.Message) {
				m.Attachments = []bridge.Attachment{{Data: []byte("x")}}
			}),
			want: map[string]any{"attachments": []any{
				map[string]any{"filename": "attachment-1", "content": "eA=="},
			}},
		},
		{
			name: "message id preserved",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("Message-ID", "<id@example.org>") }),
			want: map[string]any{"headers": map[string]any{"Message-ID": "<id@example.org>", "X-LM-Preserve-Message-ID": "true"}},
		},
		{
			name: "message id preserve off",
			cfg:  func(c *config.LettermintConfig) { c.PreserveMessageID = false },
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("Message-ID", "<id@example.org>") }),
			want: map[string]any{"headers": nil},
		},
		{
			name: "two message ids",
			msg: base(func(m *bridge.Message) {
				m.Headers = hdr("Message-ID", "<id@example.org>", "message-id", "<id2@example.org>")
			}),
			want: map[string]any{"headers": nil},
		},
		{
			name: "invalid message id",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("Message-ID", "not an id") }),
			want: map[string]any{"headers": nil},
		},
		{
			name: "route from header",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("x-lettermint-route", "marketing") }),
			want: map[string]any{"route": "marketing", "headers": nil},
		},
		{
			name: "default route",
			cfg:  func(c *config.LettermintConfig) { c.DefaultRoute = "broadcast" },
			msg:  base(nil),
			want: map[string]any{"route": "broadcast"},
		},
		{
			name: "route header beats default",
			cfg:  func(c *config.LettermintConfig) { c.DefaultRoute = "broadcast" },
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("X-Lettermint-Route", "marketing") }),
			want: map[string]any{"route": "marketing"},
		},
		{
			name: "lm tag wins",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("X-Tag", "one", "X-LM-Tag", "two") }),
			want: map[string]any{"tag": "two", "headers": nil},
		},
		{
			name: "x-tag alone",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("X-Tag", "one") }),
			want: map[string]any{"tag": "one", "headers": nil},
		},
		{
			name: "tags repeated",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Tags", "a=b, c=d", "X-LM-Tags", "e=f") }),
			want: map[string]any{"tags": []any{
				map[string]any{"name": "a", "value": "b"},
				map[string]any{"name": "c", "value": "d"},
				map[string]any{"name": "e", "value": "f"},
			}, "headers": nil},
		},
		{
			name: "metadata",
			msg: base(func(m *bridge.Message) {
				m.Headers = hdr("X-LM-Metadata-OrderId", "7", "X-Metadata-OrderId", "8", "X-Metadata-Other", "9")
			}),
			want: map[string]any{"metadata": map[string]any{"OrderId": "7", "Other": "9"}, "headers": nil},
		},
		{
			name: "metadata lm after plain",
			msg: base(func(m *bridge.Message) {
				m.Headers = hdr("X-Metadata-OrderId", "8", "X-LM-Metadata-OrderId", "7")
			}),
			want: map[string]any{"metadata": map[string]any{"OrderId": "7"}},
		},
		{
			name: "scheduled at",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Scheduled-At", "2027-01-01T10:00:00Z") }),
			want: map[string]any{"scheduled_at": "2027-01-01T10:00:00Z", "headers": nil},
		},
		{
			name: "overrides true enforced",
			msg: base(func(m *bridge.Message) {
				m.Headers = hdr("X-LM-Override-Track-Opens", "true", "X-LM-Override-Track-Clicks", "0", "X-LM-Override-TLS", "enforced")
			}),
			want: map[string]any{"settings": map[string]any{"track_opens": true, "track_clicks": false, "tls": "enforced"}, "headers": nil},
		},
		{
			name: "overrides false 1 opportunistic",
			msg: base(func(m *bridge.Message) {
				m.Headers = hdr("X-LM-Override-Track-Opens", "false", "X-LM-Override-Track-Clicks", "1", "X-LM-Override-TLS", "opportunistic")
			}),
			want: map[string]any{"settings": map[string]any{"track_opens": false, "track_clicks": true, "tls": "opportunistic"}},
		},
		{
			name: "sandbox result",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("X-Lettermint-Sandbox-Result", "hard_bounced") }),
			want: map[string]any{"sandbox_result": "hard_bounced", "headers": nil},
		},
		{
			name: "unknown lm headers dropped, others forwarded",
			msg: base(func(m *bridge.Message) {
				m.Headers = hdr("X-LM-Foo", "1", "X-Lettermint-Bar", "2", "X-Priority", "1",
					"List-Unsubscribe", "<mailto:u@example.org>", "In-Reply-To", "<p@example.org>", "References", "<p@example.org>")
			}),
			want: map[string]any{"headers": map[string]any{
				"X-Priority": "1", "List-Unsubscribe": "<mailto:u@example.org>",
				"In-Reply-To": "<p@example.org>", "References": "<p@example.org>",
			}},
		},
		{
			name: "repeated headers joined in order, original spelling kept",
			msg: base(func(m *bridge.Message) {
				m.Headers = hdr("X-Foo", "a", "x-foo", "b", "X-Foo", "c")
			}),
			want: map[string]any{"headers": map[string]any{"X-Foo": "a, b, c"}},
		},
		{
			name: "bad header names not forwarded",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("X-B ad", "1", "X-Ünï", "1", "", "1", "X-Ok", "1") }),
			want: map[string]any{"headers": map[string]any{"X-Ok": "1"}},
		},
		{
			name: "idempotency header not forwarded",
			msg:  base(func(m *bridge.Message) { m.Headers = hdr("idempotency-key", "abc") }),
			want: map[string]any{"headers": nil},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := defaultCfg()
			if c.cfg != nil {
				c.cfg(&cfg)
			}
			req, _, err := buildRequest(cfg, c.msg)
			if err != nil {
				t.Fatal(err)
			}
			got := toJSON(t, req)
			for k, want := range c.want {
				v, present := got[k]
				if want == nil {
					if present {
						t.Errorf("%s: want absent, got %v", k, v)
					}
					continue
				}
				if !reflect.DeepEqual(v, want) {
					t.Errorf("%s: got %#v want %#v", k, v, want)
				}
			}
		})
	}
}

func TestBuildRequestPlainKeys(t *testing.T) {
	req, _, err := buildRequest(defaultCfg(), base(nil))
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range toJSON(t, req) {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if want := []string{"from", "subject", "text", "to"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys %v want %v", keys, want)
	}
}

func TestBuildRequestErrors(t *testing.T) {
	cases := []struct {
		name string
		msg  *bridge.Message
		text string
	}{
		{"several hidden recipients", base(func(m *bridge.Message) {
			m.To = nil
			m.Bcc = addrs("d@example.org", "e@example.org")
		}), "Message needs a visible To or Cc recipient"},
		{"short text alone", base(func(m *bridge.Message) { m.Text = str("ok") }), "Message body empty or too short"},
		{"no body", base(func(m *bridge.Message) { m.Text = nil }), "Message body empty or too short"},
		{"bad tags", base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Tags", "nope") }), "Invalid X-LM-Tags header"},
		{"bad tags empty name", base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Tags", "=v") }), "Invalid X-LM-Tags header"},
		{"bad tags empty value", base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Tags", "a=") }), "Invalid X-LM-Tags header"},
		{"bad tags trailing comma", base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Tags", "a=b,") }), "Invalid X-LM-Tags header"},
		{"bad opens", base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Override-Track-Opens", "maybe") }), "Invalid X-LM-Override-Track-Opens header"},
		{"bad clicks", base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Override-Track-Clicks", "maybe") }), "Invalid X-LM-Override-Track-Clicks header"},
		{"bad tls", base(func(m *bridge.Message) { m.Headers = hdr("X-LM-Override-TLS", "maybe") }), "Invalid X-LM-Override-TLS header"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := buildRequest(defaultCfg(), c.msg)
			var be *bridge.Error
			if !errors.As(err, &be) {
				t.Fatalf("want *bridge.Error, got %v", err)
			}
			if be.Class != bridge.ClassInvalidMessage || be.Text != c.text {
				t.Fatalf("got class %v text %q", be.Class, be.Text)
			}
		})
	}
}

func TestIdempotencyKey(t *testing.T) {
	m := base(nil)
	fallback := "sb-" + hex.EncodeToString(m.Hash[:])

	cases := []struct {
		name string
		auto bool
		hdrs []bridge.Header
		want string
	}{
		{"app key", true, hdr("Idempotency-Key", "abc"), "abc"},
		{"app key case-insensitive name", true, hdr("IDEMPOTENCY-KEY", "abc"), "abc"},
		{"app key trimmed", true, hdr("Idempotency-Key", "  abc "), "abc"},
		{"space inside ignored", true, hdr("Idempotency-Key", "a b"), fallback},
		{"empty ignored", true, hdr("Idempotency-Key", ""), fallback},
		{"too long ignored", true, hdr("Idempotency-Key", strings.Repeat("k", 256)), fallback},
		{"max length ok", true, hdr("Idempotency-Key", strings.Repeat("k", 255)), strings.Repeat("k", 255)},
		{"non ascii ignored", true, hdr("Idempotency-Key", "äbc"), fallback},
		{"fallback", true, nil, fallback},
		{"auto off no header", false, nil, ""},
		{"auto off invalid header", false, hdr("Idempotency-Key", "a b"), ""},
		{"auto off app key", false, hdr("Idempotency-Key", "abc"), "abc"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := defaultCfg()
			cfg.AutoIdempotency = c.auto
			msg := base(func(m *bridge.Message) { m.Headers = c.hdrs })
			_, key, err := buildRequest(cfg, msg)
			if err != nil {
				t.Fatal(err)
			}
			if key != c.want {
				t.Fatalf("got %q want %q", key, c.want)
			}
		})
	}

	_, k1, _ := buildRequest(defaultCfg(), base(nil))
	_, k2, _ := buildRequest(defaultCfg(), base(nil))
	if len(k1) != 67 || k1 != k2 {
		t.Fatalf("fallback key %q / %q", k1, k2)
	}
}

func TestHTMLPassedThrough(t *testing.T) {
	// The SDK marshals the request; the mapping must hand over the raw value.
	m := base(func(m *bridge.Message) { m.HTML = str("<p>a & b</p>") })
	req, _, err := buildRequest(defaultCfg(), m)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := req.HTML.Get(); v != "<p>a & b</p>" {
		t.Fatalf("html %q", v)
	}
}

// An encoded word that decodes to CR LF in a display name must not put a line
// break into the request: it could become header injection at the provider.
func TestDisplayNameControlCharactersFromParser(t *testing.T) {
	raw := "From: =?utf-8?q?J=C3=B6rg=0D=0ABcc=3A_x=40evil.example?= <a@example.org>\r\n" +
		"To: b@example.com\r\nSubject: s\r\n\r\nHello\r\n"
	msg, err := mime.Parse("a@example.org", []string{"b@example.com"}, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg.From.Name, "\r\n") {
		t.Fatalf("the parser did not decode the CR LF (name %q), the test would be vacuous", msg.From.Name)
	}
	req, _, err := buildRequest(defaultCfg(), msg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(req.From, "\r\n") {
		t.Fatalf("from = %q, contains CR or LF", req.From)
	}
	if req.From != `"Jörg  Bcc: x@evil.example" <a@example.org>` {
		t.Errorf("from = %q", req.From)
	}
}

// Encoded CR LF in the Subject, a forwarded header and X-LM-Tag must not reach
// the request as a line break.
func TestHeaderControlCharactersFromParser(t *testing.T) {
	const enc = "=?UTF-8?Q?hello=0D=0ABcc=3A_x=40evil.example?="
	raw := "From: a@example.org\r\nTo: b@example.com\r\n" +
		"Subject: " + enc + "\r\nX-Custom: " + enc + "\r\nX-LM-Tag: " + enc + "\r\n\r\nHello\r\n"
	msg, err := mime.Parse("a@example.org", []string{"b@example.com"}, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := buildRequest(defaultCfg(), msg)
	if err != nil {
		t.Fatal(err)
	}
	const want = "hello  Bcc: x@evil.example"
	if req.Subject != want {
		t.Errorf("subject = %q, want %q", req.Subject, want)
	}
	if got := req.Headers["X-Custom"]; got != want {
		t.Errorf("headers[X-Custom] = %q, want %q", got, want)
	}
	if got, _ := req.Tag.Get(); got != want {
		t.Errorf("tag = %q, want %q", got, want)
	}
}

// A retry with the recipients in another order must send the same request
// under the same fallback idempotency key.
func TestRecipientOrderDoesNotChangeRequest(t *testing.T) {
	raw := []byte("From: a@example.org\r\nTo: b@example.com\r\nSubject: s\r\n\r\nHello\r\n")
	build := func(env []string) (map[string]any, string) {
		msg, err := mime.Parse("a@example.org", env, raw)
		if err != nil {
			t.Fatal(err)
		}
		req, key, err := buildRequest(defaultCfg(), msg)
		if err != nil {
			t.Fatal(err)
		}
		return toJSON(t, req), key
	}
	r1, k1 := build([]string{"z@example.com", "b@example.com", "m@example.com"})
	r2, k2 := build([]string{"m@example.com", "z@example.com", "b@example.com"})
	if k1 != k2 || !reflect.DeepEqual(r1, r2) {
		t.Errorf("key %q / %q\nrequest %v\nrequest %v", k1, k2, r1, r2)
	}
}

// A quoted local part matches its envelope recipient (both unquoted) and is
// sent quoted, in to only.
func TestQuotedLocalPartRecipient(t *testing.T) {
	raw := []byte("From: a@example.org\r\nTo: \"a b\"@example.org\r\nSubject: s\r\n\r\nHello\r\n")
	msg, err := mime.Parse("a@example.org", []string{"a b@example.org"}, raw)
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := buildRequest(defaultCfg(), msg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(req.To, []string{`"a b"@example.org`}) || req.BCC != nil {
		t.Errorf("to %q bcc %q", req.To, req.BCC)
	}
}

// The single hidden recipient moved to to keeps one spelling whatever the
// order of its case-differing duplicates.
func TestHiddenRecipientSpellingIndependentOfOrder(t *testing.T) {
	raw := []byte("From: a@example.org\r\nSubject: s\r\n\r\nHello\r\n")
	build := func(env []string) (map[string]any, string) {
		msg, err := mime.Parse("a@example.org", env, raw)
		if err != nil {
			t.Fatal(err)
		}
		req, key, err := buildRequest(defaultCfg(), msg)
		if err != nil {
			t.Fatal(err)
		}
		return toJSON(t, req), key
	}
	r1, k1 := build([]string{"X@example.com", "x@example.com"})
	r2, k2 := build([]string{"x@example.com", "X@example.com"})
	if k1 != k2 || !reflect.DeepEqual(r1, r2) {
		t.Errorf("key %q / %q\nrequest %v\nrequest %v", k1, k2, r1, r2)
	}
	if to, _ := r1["to"].([]any); len(to) != 1 || to[0] != "X@example.com" {
		t.Errorf("to %v", r1["to"])
	}
}

// A quoted local part with a tab stays one quoted address: the tab does not
// skip the quoting, which would leave the comma and the second address bare.
func TestReplyToQuotedLocalPartWithTab(t *testing.T) {
	raw := []byte("From: a@example.org\r\nTo: b@example.com\r\n" +
		"Reply-To: \"a\t, x@evil.example, b\"@example.org\r\nSubject: s\r\n\r\nHello\r\n")
	msg, err := mime.Parse("a@example.org", []string{"b@example.com"}, raw)
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := buildRequest(defaultCfg(), msg)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"\"a\t, x@evil.example, b\"@example.org"}; !slices.Equal(req.ReplyTo, want) {
		t.Errorf("reply_to %q, want %q", req.ReplyTo, want)
	}
}

// A 40 MiB X-LM-Tags field is refused by the parser before the tags are
// split, so parsing and building together stay far below its size.
func TestLargeTagsFieldAllocation(t *testing.T) {
	var b strings.Builder
	b.WriteString("From: alice@example.org\r\nTo: bob@example.com\r\nX-LM-Tags: ")
	for line := 0; b.Len() < 40<<20; line += 4 {
		if line >= 1000 {
			b.WriteString("\r\n ")
			line = 0
		}
		b.WriteString("a=b,")
	}
	b.WriteString("a=b\r\n\r\nbody\r\n")
	raw := []byte(b.String())

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	msg, err := mime.Parse("alice@example.org", []string{"bob@example.com"}, raw)
	if err == nil {
		_, _, err = buildRequest(defaultCfg(), msg)
	}
	d := time.Since(start)
	runtime.ReadMemStats(&after)
	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("40 MiB X-LM-Tags: %v, %d MiB allocated, err %v", d, alloc>>20, err)
	var be *bridge.Error
	if !errors.As(err, &be) || be.Text != "Malformed message" {
		t.Errorf("got %v, want Malformed message", err)
	}
	if alloc > 64<<20 {
		t.Errorf("40 MiB X-LM-Tags allocated %d MiB", alloc>>20)
	}
}
