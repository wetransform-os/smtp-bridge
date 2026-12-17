package mime

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	root, err := os.OpenRoot(filepath.Join("..", "..", "testdata"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func trim(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return strings.TrimRight(*p, "\r\n")
}

var (
	envFrom = "alice@example.org"
	envTo   = []string{"bob@example.com"}
)

func parseFixture(t *testing.T, name string) (*bridge.Message, []string) {
	t.Helper()
	msg, warns, err := ParseWithWarnings(envFrom, envTo, fixture(t, name))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return msg, warns
}

func TestParse(t *testing.T) {
	const grusse = "Grüße aus Köln"
	cases := []struct {
		fixture string
		check   func(t *testing.T, m *bridge.Message, warns []string)
	}{
		{"plain.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if trim(m.Text) != "Hello world" || m.HTML != nil || len(m.Attachments) != 0 {
				t.Errorf("text %q html %v atts %d", str(m.Text), m.HTML, len(m.Attachments))
			}
			if m.From != (bridge.Address{Name: "Alice", Addr: "alice@example.org"}) || m.Subject != "Hello" {
				t.Errorf("from %+v subject %q", m.From, m.Subject)
			}
			if m.EnvelopeFrom != envFrom || !slices.Equal(m.EnvelopeTo, envTo) {
				t.Errorf("envelope %q %v", m.EnvelopeFrom, m.EnvelopeTo)
			}
			if len(m.To) != 1 || m.To[0].Addr != "bob@example.com" || len(m.Bcc) != 0 {
				t.Errorf("to %v bcc %v", m.To, m.Bcc)
			}
		}},
		{"no-mime-headers.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if trim(m.Text) != "Just a body." || len(m.Attachments) != 0 {
				t.Errorf("text %q atts %d", str(m.Text), len(m.Attachments))
			}
		}},
		{"html-only.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if trim(m.HTML) != "<p>Hello <b>world</b></p>" || m.Text != nil {
				t.Errorf("html %q text %v", str(m.HTML), m.Text)
			}
		}},
		{"alternative.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if trim(m.Text) != "Hello text" || trim(m.HTML) != "<p>Hello html</p>" || len(m.Attachments) != 0 {
				t.Errorf("text %q html %q atts %d", str(m.Text), str(m.HTML), len(m.Attachments))
			}
		}},
		{"attachment.eml", func(t *testing.T, m *bridge.Message, warns []string) {
			if len(m.Attachments) != 1 {
				t.Fatalf("atts %d", len(m.Attachments))
			}
			a := m.Attachments[0]
			if a.Filename != "note.txt" || a.ContentType != "application/octet-stream" || a.ContentID != "" ||
				string(a.Data) != "hello attachment" {
				t.Errorf("got %+v data %q", a, a.Data)
			}
			if len(warns) != 0 {
				t.Errorf("warnings %v", warns)
			}
			if trim(m.Text) != "See attached." {
				t.Errorf("text %q", str(m.Text))
			}
		}},
		{"inline-related.eml", checkLogo},
		{"inline-mixed.eml", checkLogo},
		{"nested.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if trim(m.Text) != "Nested text" || !strings.HasPrefix(trim(m.HTML), "<p>Nested html") {
				t.Errorf("text %q html %q", str(m.Text), str(m.HTML))
			}
			if len(m.Attachments) != 2 {
				t.Fatalf("atts %d", len(m.Attachments))
			}
			inline, file := m.Attachments[0], m.Attachments[1]
			if inline.ContentID != "logo@example.org" || inline.ContentType != "image/png" || string(inline.Data) != "PNGDATA" {
				t.Errorf("inline %+v", inline)
			}
			if file.Filename != "note.txt" || file.ContentID != "" || string(file.Data) != "hello attachment" {
				t.Errorf("file %+v", file)
			}
		}},
		{"rfc2047.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if m.Subject != grusse {
				t.Errorf("subject %q", m.Subject)
			}
			if m.From.Name != "Jörg Müller" || m.From.Addr != "joerg@example.org" {
				t.Errorf("from %+v", m.From)
			}
		}},
		{"latin1-qp.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if trim(m.Text) != grusse {
				t.Errorf("text %q", str(m.Text))
			}
		}},
		{"utf8-base64.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if trim(m.Text) != grusse {
				t.Errorf("text %q", str(m.Text))
			}
		}},
		{"calendar.eml", func(t *testing.T, m *bridge.Message, warns []string) {
			if len(m.Attachments) != 1 || m.Attachments[0].ContentType != "text/calendar; charset=utf-8; method=REQUEST" ||
				string(m.Attachments[0].Data) != "BEGIN:VCALENDAR" {
				t.Errorf("atts %+v", m.Attachments)
			}
			if len(warns) != 1 {
				t.Errorf("warnings %v", warns)
			}
		}},
		{"bare-lf.eml", func(t *testing.T, m *bridge.Message, _ []string) {
			if trim(m.Text) != "Hello world" || m.HTML != nil || len(m.Attachments) != 0 || m.Subject != "Hello" {
				t.Errorf("text %q subject %q", str(m.Text), m.Subject)
			}
			crlf, _ := parseFixture(t, "plain.eml")
			if m.Hash == crlf.Hash {
				t.Error("hash must be over the bytes as given")
			}
			if bytes.Contains(m.Raw, []byte("\r")) {
				t.Error("Raw must be the bytes as given")
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			m, warns := parseFixture(t, c.fixture)
			c.check(t, m, warns)
		})
	}
}

func TestParseTextAttachmentKeepsBytes(t *testing.T) {
	m, _ := parseFixture(t, "text-attachment-latin1.eml")
	if trim(m.Text) != "See attached." {
		t.Errorf("text %q", str(m.Text))
	}
	if len(m.Attachments) != 2 {
		t.Fatalf("atts %d", len(m.Attachments))
	}
	// the bytes stay iso-8859-1 (transfer-decoded only), so the charset stays in the label
	const want = "stadt;gr\xfc\xdfe\r\nK\xf6ln;ja"
	for i, a := range m.Attachments {
		if got := strings.TrimRight(string(a.Data), "\r\n"); got != want {
			t.Errorf("attachment %d: data %q want %q", i, got, want)
		}
		if a.ContentType != "text/csv; charset=iso-8859-1" {
			t.Errorf("attachment %d: content type %q", i, a.ContentType)
		}
	}
	if m.Attachments[0].Filename != "k.csv" {
		t.Errorf("filename %q", m.Attachments[0].Filename)
	}
}

func checkLogo(t *testing.T, m *bridge.Message, warns []string) {
	t.Helper()
	if !strings.HasPrefix(trim(m.HTML), "<p><img") {
		t.Errorf("html %q", str(m.HTML))
	}
	if len(m.Attachments) != 1 {
		t.Fatalf("atts %d", len(m.Attachments))
	}
	a := m.Attachments[0]
	if a.ContentID != "logo@example.org" || a.ContentType != "image/png" || string(a.Data) != "PNGDATA" {
		t.Errorf("got %+v", a)
	}
	if len(warns) != 0 {
		t.Errorf("warnings %v", warns)
	}
}

func TestParseHeaders(t *testing.T) {
	m, _ := parseFixture(t, "headers.eml")
	want := []bridge.Header{
		{Name: "X-Priority", Value: "1"},
		{Name: "List-Unsubscribe", Value: "<https://example.org/unsubscribe>"},
		{Name: "In-Reply-To", Value: "<prev@example.org>"},
		{Name: "References", Value: "<first@example.org> <prev@example.org>"},
		{Name: "Message-ID", Value: "<msg-1@example.org>"},
		{Name: "X-LM-Tag", Value: "welcome"},
		{Name: "X-LM-Tags", Value: "one"},
		{Name: "X-LM-Tags", Value: "two"},
	}
	if !slices.Equal(m.Headers, want) {
		t.Errorf("got  %+v\nwant %+v", m.Headers, want)
	}
	if len(m.ReplyTo) != 1 || m.ReplyTo[0].Addr != "reply@example.org" {
		t.Errorf("reply-to %v", m.ReplyTo)
	}
}

func TestParseBccHeaderNeverForwarded(t *testing.T) {
	m, _, err := ParseWithWarnings(envFrom, []string{"bob@example.com", "dave@example.com", "BOB@example.com"}, fixture(t, "headers.eml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := addrs(m.To); !slices.Equal(got, []string{"bob@example.com"}) {
		t.Errorf("to %v", got)
	}
	if got := addrs(m.Bcc); !slices.Equal(got, []string{"dave@example.com"}) {
		t.Errorf("bcc %v", got)
	}
	if len(m.EnvelopeTo) != 3 {
		t.Errorf("envelope must keep the original list: %v", m.EnvelopeTo)
	}
	for _, h := range m.Headers {
		if strings.EqualFold(h.Name, "Bcc") {
			t.Error("Bcc header forwarded")
		}
	}
	if m.Hash != bridge.HashMessage(m.EnvelopeFrom, m.EnvelopeTo, m.Raw) {
		t.Error("hash mismatch")
	}
}

func TestParseResentBccNeverForwarded(t *testing.T) {
	raw := "From: a@example.org\r\nTo: b@example.com\r\nResent-Bcc: hidden@example.com\r\n" +
		"Resent-From: a@example.org\r\nSubject: s\r\n\r\nHello\r\n"
	m, _, err := ParseWithWarnings(envFrom, []string{"b@example.com", "hidden@example.com"}, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	var resentFrom bool
	for _, h := range m.Headers {
		if strings.EqualFold(h.Name, "Resent-Bcc") {
			t.Error("Resent-Bcc header forwarded")
		}
		resentFrom = resentFrom || strings.EqualFold(h.Name, "Resent-From")
	}
	if !resentFrom {
		t.Error("Resent-From dropped, only Resent-Bcc should be")
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct{ fixture, text string }{
		{"no-from.eml", "Message needs exactly one From address"},
		{"two-from.eml", "Message needs exactly one From address"},
		{"bad-from.eml", "Message needs exactly one From address"},
		{"unknown-charset.eml", "Malformed message"},
	}
	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			m, err := Parse(envFrom, envTo, fixture(t, c.fixture))
			if m != nil {
				t.Error("message with error")
			}
			var be *bridge.Error
			if !errors.As(err, &be) || be.Class != bridge.ClassInvalidMessage || be.Text != c.text {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestParseMalformed(t *testing.T) {
	raw := []byte("From: alice@example.org\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: x-unknown\r\n\r\nbody\r\n")
	_, err := Parse(envFrom, envTo, raw)
	var be *bridge.Error
	if !errors.As(err, &be) || be.Class != bridge.ClassInvalidMessage || be.Text != "Malformed message" {
		t.Fatalf("got %v", err)
	}
}

func TestParseEmptyBodyIsNotNil(t *testing.T) {
	raw := []byte("From: alice@example.org\r\nSubject: x\r\n\r\n")
	m, err := Parse(envFrom, envTo, raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.Text == nil || *m.Text != "" {
		t.Errorf("text %v", m.Text)
	}
}

func TestParseEmptySubject(t *testing.T) {
	m, err := Parse(envFrom, envTo, []byte("From: alice@example.org\r\n\r\nx\r\n"))
	if err != nil || m.Subject != "" {
		t.Fatalf("%v %q", err, m.Subject)
	}
}

// An encoded word may decode to CR, LF or other control characters. After
// decoding they would be raw in the API request, so they become spaces.
func TestParseControlCharactersBecomeSpaces(t *testing.T) {
	// "hello\r\nBcc: x@evil.example" as a B and a Q encoded word, and a
	// filename with a tab and a CR LF.
	raw := "From: alice@example.org\r\n" +
		"To: bob@example.com\r\n" +
		"Subject: =?UTF-8?B?aGVsbG8NCkJjYzogeEBldmlsLmV4YW1wbGU=?=\r\n" +
		"X-Custom: =?UTF-8?Q?hello=0D=0ABcc=3A_x=40evil.example?=\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nHello\r\n" +
		"--b\r\nContent-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"=?UTF-8?Q?a=09b=0D=0Ac.txt?=\"\r\n\r\ndata\r\n" +
		"--b--\r\n"
	m, err := Parse(envFrom, envTo, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if want := "hello  Bcc: x@evil.example"; m.Subject != want {
		t.Errorf("subject %q, want %q", m.Subject, want)
	}
	want := []bridge.Header{{Name: "X-Custom", Value: "hello  Bcc: x@evil.example"}}
	if !slices.Equal(m.Headers, want) {
		t.Errorf("headers %+v, want %+v", m.Headers, want)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Filename != "a b  c.txt" {
		t.Errorf("attachments %+v", m.Attachments)
	}
}

// 8-bit text that is not valid UTF-8 and declares no other charset (none,
// us-ascii or utf-8) is decoded as Windows-1252, with one warning, instead of
// reaching the API as invalid UTF-8 (which the JSON encoder turns into U+FFFD).
func TestParseUndeclared8BitAsWindows1252(t *testing.T) {
	const grusse = "Grüße aus Köln"
	cases := []struct {
		fixture string
		check   func(t *testing.T, m *bridge.Message)
	}{
		{"8bit-no-charset.eml", func(t *testing.T, m *bridge.Message) {
			if trim(m.Text) != grusse {
				t.Errorf("text %q", str(m.Text))
			}
		}},
		{"8bit-us-ascii.eml", func(t *testing.T, m *bridge.Message) {
			if trim(m.Text) != grusse {
				t.Errorf("text %q", str(m.Text))
			}
		}},
		{"8bit-html-utf8.eml", func(t *testing.T, m *bridge.Message) {
			if trim(m.HTML) != "<p>"+grusse+"</p>" {
				t.Errorf("html %q", str(m.HTML))
			}
		}},
		{"8bit-headers.eml", func(t *testing.T, m *bridge.Message) {
			if m.Subject != grusse {
				t.Errorf("subject %q", m.Subject)
			}
			want := []bridge.Header{{Name: "X-Note", Value: "Köln"}}
			if !slices.Equal(m.Headers, want) {
				t.Errorf("headers %+v", m.Headers)
			}
			if m.From != (bridge.Address{Name: "Jörg", Addr: "alice@example.org"}) {
				t.Errorf("from %+v", m.From)
			}
			if trim(m.Text) != "Hello" {
				t.Errorf("text %q", str(m.Text))
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			m, warns := parseFixture(t, c.fixture)
			c.check(t, m)
			if len(warns) != 1 || strings.Contains(warns[0], "Köln") || strings.Contains(warns[0], "Gr") {
				t.Errorf("want one warning without content, got %q", warns)
			}
		})
	}
}

func TestParseValidUTF8WithoutCharsetUnchanged(t *testing.T) {
	m, warns := parseFixture(t, "utf8-no-charset.eml")
	if trim(m.Text) != "Grüße aus Köln" || m.Subject != "Grüße" {
		t.Errorf("text %q subject %q", str(m.Text), m.Subject)
	}
	if len(warns) != 0 {
		t.Errorf("warnings %v", warns)
	}
}

// Bytes that Windows-1252 leaves undefined (0x81, 0x8D, 0x8F, 0x90, 0x9D) do
// not make the parse fail, in the body or in the Subject.
func TestParseWindows1252UndefinedBytes(t *testing.T) {
	raw := "From: alice@example.org\r\nSubject: a\x81b\x9dc\r\n\r\nx\x81\x8d\x8f\x90\x9dy\xe9\r\n"
	m, warns, err := ParseWithWarnings(envFrom, envTo, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if want := "x\uFFFD\uFFFD\uFFFD\uFFFD\uFFFDyé\r\n"; *m.Text != want || !utf8.ValidString(*m.Text) {
		t.Errorf("text %q, want %q", *m.Text, want)
	}
	if m.Subject != "a\uFFFDb\uFFFDc" || strings.ContainsFunc(m.Subject, unicode.IsControl) {
		t.Errorf("subject %q", m.Subject)
	}
	if len(warns) != 1 {
		t.Errorf("warnings %v", warns)
	}
}

// Text that is mostly valid UTF-8 with a few invalid bytes keeps its UTF-8;
// only the invalid bytes become U+FFFD. Re-decoding it as Windows-1252 would
// turn every non-ASCII character into mojibake.
func TestParseMostlyUTF8KeptWithReplacement(t *testing.T) {
	cases := []struct {
		name, raw string
		subject   string
		text      string
	}{
		{
			name:    "subject cut inside a character",
			raw:     "From: alice@example.org\r\nSubject: Grüße aus Köln und M\xc3\r\n\r\nHello\r\n",
			subject: "Grüße aus Köln und M\uFFFD",
			text:    "Hello\r\n",
		},
		{
			name:    "utf-8 body with one stray Latin-1 byte",
			raw:     "From: alice@example.org\r\nSubject: s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nGrüße aus Köln, caf\xe9\r\n",
			subject: "s",
			text:    "Grüße aus Köln, caf\uFFFD\r\n",
		},
		{
			name: "quoted-printable utf-8 body cut inside a character",
			raw: "From: alice@example.org\r\nSubject: s\r\nContent-Type: text/plain; charset=utf-8\r\n" +
				"Content-Transfer-Encoding: quoted-printable\r\n\r\nGr=C3=BC=C3=9Fe =C3\r\n",
			subject: "s",
			text:    "Grüße \uFFFD\r\n",
		},
		{
			name:    "subject cut inside an emoji after one umlaut",
			raw:     "From: alice@example.org\r\nSubject: Bestellung bestätigt \xf0\x9f\x8e\r\n\r\nHello\r\n",
			subject: "Bestellung bestätigt \uFFFD",
			text:    "Hello\r\n",
		},
		{
			name:    "subject cut inside an emoji after two characters",
			raw:     "From: alice@example.org\r\nSubject: Café ☕ offer \xf0\x9f\x8e\r\n\r\nHello\r\n",
			subject: "Café ☕ offer \uFFFD",
			text:    "Hello\r\n",
		},
		{
			name:    "subject cut inside a euro sign",
			raw:     "From: alice@example.org\r\nSubject: Preis 5 € und 10 \xe2\x82\r\n\r\nHello\r\n",
			subject: "Preis 5 € und 10 \uFFFD",
			text:    "Hello\r\n",
		},
		{
			name:    "CJK subject cut inside a character",
			raw:     "From: alice@example.org\r\nSubject: 日本語\xe3\x81\r\n\r\nHello\r\n",
			subject: "日本語\uFFFD",
			text:    "Hello\r\n",
		},
		{
			name:    "Latin-1 with one accidental valid pair is still Windows-1252",
			raw:     "From: alice@example.org\r\nSubject: D\xe9j\xe0 vu \xc3\xa9t\xe9 na\xefve\r\n\r\nHello\r\n",
			subject: "Déjà vu Ã©té naïve",
			text:    "Hello\r\n",
		},
		{
			name:    "Windows-1252 tie: Viel „Spaß“ beim Lesen",
			raw:     "From: alice@example.org\r\nSubject: Viel \x84Spa\xdf\x93 beim Lesen\r\n\r\nHello\r\n",
			subject: "Viel „Spaß“ beim Lesen",
			text:    "Hello\r\n",
		},
		{
			name:    "Windows-1252 tie: Ein „Gruß“ aus Bonn",
			raw:     "From: alice@example.org\r\nSubject: Ein \x84Gru\xdf\x93 aus Bonn\r\n\r\nHello\r\n",
			subject: "Ein „Gruß“ aus Bonn",
			text:    "Hello\r\n",
		},
		{
			name:    "Windows-1252 tie: “Spaß”",
			raw:     "From: alice@example.org\r\nSubject: \x93Spa\xdf\x94\r\n\r\nHello\r\n",
			subject: "“Spaß”",
			text:    "Hello\r\n",
		},
		{
			name:    "Windows-1252 tie: Unser „MENÜ“",
			raw:     "From: alice@example.org\r\nSubject: Unser \x84MEN\xdc\x93\r\n\r\nHello\r\n",
			subject: "Unser „MENÜ“",
			text:    "Hello\r\n",
		},
		{
			name:    "Windows-1252 tie: «CAFÉ»",
			raw:     "From: alice@example.org\r\nSubject: \xabCAF\xc9\xbb\r\n\r\nHello\r\n",
			subject: "«CAFÉ»",
			text:    "Hello\r\n",
		},
		{
			name:    "Windows-1252 tie: Fläche: Maß²",
			raw:     "From: alice@example.org\r\nSubject: Fl\xe4che: Ma\xdf\xb2\r\n\r\nHello\r\n",
			subject: "Fläche: Maß²",
			text:    "Hello\r\n",
		},
		{
			name:    "pure Latin-1 body is still Windows-1252",
			raw:     "From: alice@example.org\r\nSubject: s\r\n\r\nGr\xfc\xdfe aus K\xf6ln, caf\xe9\r\n",
			subject: "s",
			text:    "Grüße aus Köln, café\r\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, warns, err := ParseWithWarnings(envFrom, envTo, []byte(c.raw))
			if err != nil {
				t.Fatal(err)
			}
			if m.Subject != c.subject {
				t.Errorf("subject %q, want %q", m.Subject, c.subject)
			}
			if str(m.Text) != c.text {
				t.Errorf("text %q, want %q", str(m.Text), c.text)
			}
			if len(warns) != 1 {
				t.Errorf("want one warning, got %q", warns)
			}
		})
	}
}

// A raw control character in a Content-ID (a bare CR is no line end for the
// header reader) becomes a space; an ID of nothing else counts as none.
func TestParseContentIDControlCharacters(t *testing.T) {
	cases := []struct{ cid, want string }{
		{"<a\rX-Evil: y@x>", "a X-Evil: y@x"},
		{"<a\x00b\x7f@x>", "a b @x"},
		{"<\r>", ""},
	}
	for _, c := range cases {
		raw := "From: alice@example.org\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/related; boundary=b\r\n\r\n" +
			"--b\r\nContent-Type: text/plain\r\n\r\nHello\r\n" +
			"--b\r\nContent-Type: image/png\r\nContent-ID: " + c.cid + "\r\n\r\nPNG\r\n--b--\r\n"
		m, err := Parse(envFrom, envTo, []byte(raw))
		if err != nil {
			t.Fatalf("%q: %v", c.cid, err)
		}
		if len(m.Attachments) != 1 || m.Attachments[0].ContentID != c.want {
			t.Errorf("%q: attachments %+v, want content id %q", c.cid, m.Attachments, c.want)
		}
	}
}

// A raw 8-bit byte in the address itself is never guessed: the repaired text
// may name a different mailbox. Display names keep the repair.
func TestParseNeverGuessesAddress(t *testing.T) {
	t.Run("From", func(t *testing.T) {
		for _, from := range []string{"j\xf6rg@example.org", "J\xf6rg <a@k\xf6ln.example>"} {
			raw := "From: " + from + "\r\nTo: bob@example.com\r\nSubject: s\r\n\r\nHello\r\n"
			_, err := Parse(envFrom, envTo, []byte(raw))
			var be *bridge.Error
			if !errors.As(err, &be) || be.Text != "Message needs exactly one From address" {
				t.Errorf("%q: got %v", from, err)
			}
		}
	})
	t.Run("To", func(t *testing.T) {
		raw := "From: alice@example.org\r\nTo: J\xf6rg <j\xf6rg@example.com>, bob@example.com\r\n" +
			"Cc: carol@example.com\r\nSubject: s\r\n\r\nHello\r\n"
		m, err := Parse(envFrom, []string{"bob@example.com", "carol@example.com"}, []byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		// The To header counts as absent: bob becomes a hidden recipient.
		if len(m.To) != 0 || !slices.Equal(addrs(m.Cc), []string{"carol@example.com"}) ||
			!slices.Equal(addrs(m.Bcc), []string{"bob@example.com"}) {
			t.Errorf("to %v cc %v bcc %v", m.To, m.Cc, m.Bcc)
		}
	})
	t.Run("display name only", func(t *testing.T) {
		raw := "From: J\xf6rg <a@example.org>\r\nTo: B\xe4rbel <bob@example.com>\r\nSubject: s\r\n\r\nHello\r\n"
		m, err := Parse(envFrom, envTo, []byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if m.From.Name != "Jörg" || len(m.To) != 1 || m.To[0].Name != "Bärbel" {
			t.Errorf("from %+v to %+v", m.From, m.To)
		}
	})
}

// Only address headers are checked for guessed addresses: a repaired Subject
// that looks like an address is kept.
func TestParseAddressLikeSubjectKept(t *testing.T) {
	raw := "From: alice@example.org\r\nSubject: j\xf6rg@example.org\r\n\r\nHello\r\n"
	m, err := Parse(envFrom, envTo, []byte(raw))
	if err != nil || m.Subject != "jörg@example.org" {
		t.Fatalf("%v %q", err, m.Subject)
	}
}

// Each To, Cc and Reply-To line is parsed on its own: an unbalanced quote in
// one line cannot change how the next one is read, so no repaired address
// gets through by being split over lines, and a bad line costs only itself.
func TestParseAddressLinesParsedOnTheirOwn(t *testing.T) {
	env := []string{"jörg@example.com", "a@example.com", "b@example.com", "c@example.com", "d@example.com"}
	cases := []struct {
		name, headers string
		to, replyTo   []string
	}{
		{
			name:    "two-line Reply-To",
			headers: "To: d@example.com\r\nReply-To: \"x\r\nReply-To: \" <j\xf6rg@example.com>\r\n",
			to:      []string{"d@example.com"},
		},
		{
			name:    "two-line To",
			headers: "To: \"x\r\nTo: \" <j\xf6rg@example.com>\r\nCc: d@example.com\r\n",
		},
		{
			name:    "mixed Reply-To",
			headers: "To: d@example.com\r\nReply-To: j\xf6rg@example.com, \"x\r\nReply-To: \" <b@example.com>\r\n",
			to:      []string{"d@example.com"},
		},
		{
			name: "three-line To",
			headers: "To: \"x\r\nTo: \" <a@example.com>, j\xf6rg@example.com, \"<b@example.com>\r\n" +
				"To: \" <c@example.com>\r\n",
			to: []string{"b@example.com"}, // the middle line alone: one address, the 8-bit byte in its name
		},
		{
			name:    "two well-formed To lines",
			headers: "To: a@example.com\r\nTo: b@example.com\r\n",
			to:      []string{"a@example.com", "b@example.com"},
		},
		{
			name:    "bad line next to a good line",
			headers: "To: \"unbalanced <a@example.com>\r\nTo: b@example.com\r\nReply-To: <<\r\nReply-To: c@example.com\r\n",
			to:      []string{"b@example.com"},
			replyTo: []string{"c@example.com"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := "From: alice@example.org\r\n" + c.headers + "Subject: s\r\n\r\nHello\r\n"
			m, err := Parse(envFrom, env, []byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range slices.Concat(m.To, m.Cc, m.ReplyTo) {
				if strings.Contains(a.Addr, "ö") {
					t.Errorf("guessed address %q", a.Addr)
				}
			}
			if got := addrs(m.To); !slices.Equal(got, c.to) {
				t.Errorf("to %v, want %v", got, c.to)
			}
			if got := addrs(m.ReplyTo); !slices.Equal(got, c.replyTo) {
				t.Errorf("reply-to %v, want %v", got, c.replyTo)
			}
		})
	}
}

// A multipart part below the top level with Content-Disposition: attachment
// is one attachment: its bytes as received, its filename and its content type
// with the boundary. It is not walked into.
func TestParseAttachedMultipart(t *testing.T) {
	m, _ := parseFixture(t, "attached-multipart.eml")
	if trim(m.Text) != "Outer text" || m.HTML != nil {
		t.Errorf("text %q html %v", str(m.Text), m.HTML)
	}
	if len(m.Attachments) != 1 {
		t.Fatalf("attachments %+v", m.Attachments)
	}
	a := m.Attachments[0]
	want := "--inner\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nInner text\r\n" +
		"--inner\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Inner html</p>\r\n--inner--\r\n"
	if a.Filename != "parts.eml" || string(a.Data) != want {
		t.Errorf("filename %q data %q", a.Filename, a.Data)
	}
	if a.ContentType != "multipart/alternative; boundary=inner" {
		t.Errorf("content type %q", a.ContentType)
	}
}

// manyParts builds a multipart/mixed message with a text body and n further
// parts; ctype gives the content type of part i.
func manyParts(n int, ctype func(i int) string) []byte {
	var b strings.Builder
	b.WriteString("From: alice@example.org\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nHello\r\n")
	for i := range n {
		b.WriteString("--b\r\nContent-Type: " + ctype(i) + "\r\n\r\nx\r\n")
	}
	b.WriteString("--b--\r\n")
	return []byte(b.String())
}

func wantMalformed(t *testing.T, err error) {
	t.Helper()
	var be *bridge.Error
	if !errors.As(err, &be) || be.Class != bridge.ClassInvalidMessage || be.Text != "Malformed message" {
		t.Fatalf("got %v, want Malformed message", err)
	}
}

// At most 1000 entities below the top level, containers included.
func TestParsePartLimit(t *testing.T) {
	named := func(i int) string { return fmt.Sprintf("application/octet-stream; name=f%d", i) }
	if _, err := Parse(envFrom, envTo, manyParts(999, named)); err != nil { // 1000 with the body
		t.Fatalf("1000 parts: %v", err)
	}
	_, err := Parse(envFrom, envTo, manyParts(1000, named))
	wantMalformed(t, err)

	start := time.Now()
	_, err = Parse(envFrom, envTo, manyParts(5000, named))
	wantMalformed(t, err)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("5000 parts took %v", d)
	}

	// Nested containers count: 500 containers of one part each are 1000
	// entities, one more container is over.
	nested := func(n int) []byte {
		var b strings.Builder
		b.WriteString("From: alice@example.org\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=b\r\n\r\n")
		for range n {
			b.WriteString("--b\r\nContent-Type: multipart/mixed; boundary=c\r\n\r\n" +
				"--c\r\nContent-Type: text/plain\r\n\r\nx\r\n--c--\r\n")
		}
		b.WriteString("--b--\r\n")
		return []byte(b.String())
	}
	if _, err := Parse(envFrom, envTo, nested(500)); err != nil {
		t.Fatalf("500 containers: %v", err)
	}
	_, err = Parse(envFrom, envTo, nested(501))
	wantMalformed(t, err)
}

// At most 10 distinct warnings, then one note without content.
func TestParseWarningLimit(t *testing.T) {
	_, warns, err := ParseWithWarnings(envFrom, envTo, manyParts(50, func(i int) string { return fmt.Sprintf("application/x-t%d", i) }))
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 11 || warns[10] != "further warnings suppressed" {
		t.Errorf("warnings %q", warns)
	}

	_, warns, err = ParseWithWarnings(envFrom, envTo, manyParts(50, func(int) string { return "application/x-same" }))
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 1 {
		t.Errorf("warnings %q", warns)
	}

	long := "application/x-" + strings.Repeat("a", 5000)
	_, warns, err = ParseWithWarnings(envFrom, envTo, manyParts(1, func(int) string { return long }))
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 1 || len(warns[0]) > 200 || strings.Contains(warns[0], strings.Repeat("a", 101)) {
		t.Errorf("warning of %d bytes: %.120q", len(warns[0]), warns[0])
	}
}

// dispMessage is a multipart/mixed message whose first part is a text part
// with the given Content-Disposition line (none when empty), followed by the
// real body.
func dispMessage(disp string) []byte {
	first := "--b\r\nContent-Type: text/plain\r\n"
	if disp != "" {
		first += "Content-Disposition: " + disp + "\r\n"
	}
	return []byte("From: alice@example.org\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n" + first + "\r\nfile text\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nreal body\r\n--b--\r\n")
}

// A present Content-Disposition that does not parse refuses the message, as a
// malformed Content-Type does: ignoring it could make an attachment the body.
func TestParseMalformedContentDisposition(t *testing.T) {
	for _, disp := range []string{`attachment; filename="unterminated.txt`, "attachment; filename=a b.txt"} {
		_, err := Parse(envFrom, envTo, dispMessage(disp))
		wantMalformed(t, err)
	}
	top := "From: alice@example.org\r\nContent-Disposition: attachment; filename=\"x\r\n\r\nbody\r\n"
	_, err := Parse(envFrom, envTo, []byte(top))
	wantMalformed(t, err)

	cases := []struct{ disp, text, filename string }{
		{"", "file text", ""},
		{"inline", "file text", ""},
		{`attachment; filename="a b.txt"`, "real body", "a b.txt"},
		{"attachment; filename*=UTF-8''a%20b.txt", "real body", "a b.txt"},
	}
	for _, c := range cases {
		m, err := Parse(envFrom, envTo, dispMessage(c.disp))
		if err != nil {
			t.Fatalf("%q: %v", c.disp, err)
		}
		if trim(m.Text) != c.text {
			t.Errorf("%q: text %q", c.disp, str(m.Text))
		}
		if c.filename != "" && (len(m.Attachments) != 1 || m.Attachments[0].Filename != c.filename) {
			t.Errorf("%q: attachments %+v", c.disp, m.Attachments)
		}
	}
}

// parseAlloc parses raw and returns the bytes allocated, the time and the error.
func parseAlloc(raw []byte) (uint64, time.Duration, error) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	_, err := Parse(envFrom, envTo, raw)
	d := time.Since(start)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, d, err
}

// A 40 MiB block of tiny header fields must be refused before the header
// reader allocates for each field. 64 MiB of allocation covers the copy made
// when line endings are normalised plus small change; allocating per field
// costs several hundred bytes each, gigabytes in total.
func TestParseHeaderFloodAllocation(t *testing.T) {
	flood := strings.Repeat("a:\r\n", 10<<20) // 40 MiB, about 10 million fields

	top := []byte("From: alice@example.org\r\n" + flood + "\r\nbody\r\n")
	alloc, d, err := parseAlloc(top)
	t.Logf("top-level flood: %v, %d MiB allocated, err %v", d, alloc>>20, err)
	wantMalformed(t, err)
	if alloc > 64<<20 {
		t.Errorf("top-level flood allocated %d MiB", alloc>>20)
	}

	part := []byte("From: alice@example.org\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\n" + flood + "\r\nbody\r\n--b--\r\n")
	alloc, d, err = parseAlloc(part)
	t.Logf("part flood: %v, %d MiB allocated, err %v", d, alloc>>20, err)
	wantMalformed(t, err)
	if alloc > 64<<20 {
		t.Errorf("part flood allocated %d MiB", alloc>>20)
	}
}

// fields returns n header lines "X-F: v", each followed by fold continuation
// lines when fold is set.
func fields(n int, fold bool) string {
	var b strings.Builder
	for range n {
		b.WriteString("X-F: v\r\n")
		if fold {
			b.WriteString(" continued\r\n\tagain\r\n")
		}
	}
	return b.String()
}

// One budget of 10000 header fields for the whole message: the top-level
// header and the header of every entity. Continuation lines do not count.
func TestParseHeaderFieldLimit(t *testing.T) {
	top := func(n int, fold bool) []byte { // From plus n-1 fields
		return []byte("From: alice@example.org\r\n" + fields(n-1, fold) + "\r\nbody\r\n")
	}
	if _, err := Parse(envFrom, envTo, top(10000, false)); err != nil {
		t.Fatalf("10000 fields: %v", err)
	}
	_, err := Parse(envFrom, envTo, top(10001, false))
	wantMalformed(t, err)
	if _, err := Parse(envFrom, envTo, top(10000, true)); err != nil {
		t.Fatalf("10000 folded fields: %v", err)
	}

	// 3 top-level fields; two parts with Content-Type plus fillers; nested
	// multipart part headers count as well.
	parts := func(n int) []byte { // n fields in total
		rest := n - 7 // top 3, text part 1, container 2, inner part 1
		a, b := rest/2, rest-rest/2
		return []byte("From: alice@example.org\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
			"--b\r\nContent-Type: text/plain\r\n" + fields(a, true) + "\r\nbody\r\n" +
			"--b\r\nContent-Type: multipart/mixed; boundary=c\r\nX-G: 1\r\n\r\n" +
			"--c\r\nContent-Type: application/octet-stream; name=x\r\n" + fields(b, false) + "\r\ndata\r\n--c--\r\n" +
			"--b--\r\n")
	}
	if _, err := Parse(envFrom, envTo, parts(10000)); err != nil {
		t.Fatalf("10000 fields across parts: %v", err)
	}
	_, err = Parse(envFrom, envTo, parts(10001))
	wantMalformed(t, err)
}

// A last header field that ends at the end of the data, without a line
// ending (possible over BDAT), counts like any other.
func TestParseHeaderFieldLimitAtEOF(t *testing.T) {
	cut := func(n int) []byte { // From, n fields, a last field without newline
		return []byte("From: alice@example.org\r\n" + fields(n, false) + "X-Last: v")
	}
	if _, err := Parse(envFrom, envTo, cut(9998)); err != nil {
		t.Fatalf("10000 fields: %v", err)
	}
	_, err := Parse(envFrom, envTo, cut(9999))
	wantMalformed(t, err)
	// A part header cut off at the end is refused anyway (the part has no
	// delimiter after it), so there is no accepted counterpart to test.
}

// folded returns a header field of about size bytes: the name, then item
// repeated, folded onto a new line every 1000 bytes.
func folded(name, item string, size int) string {
	var b strings.Builder
	b.Grow(size + size/500)
	b.WriteString(name + ": ")
	for line := 0; b.Len() < size; line += len(item) {
		if line >= 1000 {
			b.WriteString("\r\n ")
			line = 0
		}
		b.WriteString(item)
	}
	b.WriteString("\r\n")
	return b.String()
}

// A 40 MiB folded To field is refused before the header reader and the
// address parser allocate for it.
func TestParseLargeAddressFieldAllocation(t *testing.T) {
	raw := []byte("From: alice@example.org\r\n" + folded("To", "a@example.org,", 40<<20) + "\r\nbody\r\n")
	alloc, d, err := parseAlloc(raw)
	t.Logf("40 MiB To: %v, %d MiB allocated, err %v", d, alloc>>20, err)
	wantMalformed(t, err)
	if alloc > 64<<20 {
		t.Errorf("40 MiB To allocated %d MiB", alloc>>20)
	}
}

// pad returns a header field "X-Pad: ..." of exactly n bytes, folded every
// 100 bytes and ended by CRLF.
func pad(n int) string {
	var b strings.Builder
	b.WriteString("X-Pad: ")
	for line := 0; b.Len() < n-2; line++ {
		if line >= 100 && n-2-b.Len() >= 4 {
			b.WriteString("\r\n ")
			line = 0
		}
		b.WriteByte('a')
	}
	b.WriteString("\r\n")
	return b.String()
}

// One budget of 1 MiB of header bytes for the whole message: every line of
// the top-level header and of every entity header, continuation lines, line
// endings and the empty line that ends a header included.
func TestParseHeaderByteLimit(t *testing.T) {
	const from = "From: alice@example.org\r\n"
	top := func(n int) []byte { // n header bytes
		return []byte(from + pad(n-len(from)-2) + "\r\nbody\r\n")
	}
	if _, err := Parse(envFrom, envTo, top(maxHeaderBytes)); err != nil {
		t.Fatalf("1 MiB header: %v", err)
	}
	_, err := Parse(envFrom, envTo, top(maxHeaderBytes+1))
	wantMalformed(t, err)

	// A header cut off at the end of the data counts up to its last byte.
	cut := func(n int) []byte {
		p := pad(n - len(from) + 2)
		return []byte(from + p[:len(p)-2])
	}
	if _, err := Parse(envFrom, envTo, cut(maxHeaderBytes)); err != nil {
		t.Fatalf("1 MiB header without line ending: %v", err)
	}
	_, err = Parse(envFrom, envTo, cut(maxHeaderBytes+1))
	wantMalformed(t, err)

	// The top-level header and three entity headers, one of them nested,
	// share the budget; delimiter lines and bodies do not count.
	parts := func(n int) []byte {
		h0 := from + "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n"
		h1 := "Content-Type: text/plain\r\n"
		h2 := "Content-Type: multipart/mixed; boundary=c\r\n"
		h3 := "Content-Type: application/octet-stream; name=x\r\n"
		rest := n - len(h0) - len(h1) - len(h2) - len(h3) - 3*2
		a, b, c := rest/3, rest/3, rest-2*(rest/3)
		return []byte(h0 +
			"--b\r\n" + h1 + pad(a) + "\r\nbody\r\n" +
			"--b\r\n" + h2 + pad(b) + "\r\n" +
			"--c\r\n" + h3 + pad(c) + "\r\ndata\r\n--c--\r\n" +
			"--b--\r\n")
	}
	if _, err := Parse(envFrom, envTo, parts(maxHeaderBytes)); err != nil {
		t.Fatalf("1 MiB across parts: %v", err)
	}
	_, err = Parse(envFrom, envTo, parts(maxHeaderBytes+1))
	wantMalformed(t, err)

	subject := []byte(from + "Subject: " + strings.Repeat("a", 2<<20) + "\r\n\r\nbody\r\n")
	_, err = Parse(envFrom, envTo, subject)
	wantMalformed(t, err)
}

// A large body under small headers is not affected by the header budget.
func TestParseLargeBodySmallHeaders(t *testing.T) {
	line := strings.Repeat("x", 76) + "\r\n"
	body := strings.Repeat(line, (30<<20)/len(line))
	raw := []byte("From: alice@example.org\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\n" + body +
		"--b\r\nContent-Type: application/octet-stream; name=x\r\n\r\n" + body + "--b--\r\n")
	m, err := Parse(envFrom, envTo, raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.Text == nil || len(*m.Text) < 30<<20-100 || len(m.Attachments) != 1 || len(m.Attachments[0].Data) < 30<<20-100 {
		t.Errorf("text %d bytes, %d attachments", len(str(m.Text)), len(m.Attachments))
	}
}

// words returns n RFC 2047 encoded words in a charset that is converted
// through go-message/charset, separated by spaces.
func words(n int) string {
	return strings.TrimSuffix(strings.Repeat("=?866?q?a?= ", n), " ")
}

// wordsMessage has top encoded words in an X-A field and part in the
// filename of a part's Content-Disposition.
func wordsMessage(top, part int) []byte {
	var b strings.Builder
	b.WriteString("From: alice@example.org\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n")
	if top > 0 {
		b.WriteString("X-A: " + words(top) + "\r\n")
	}
	b.WriteString("\r\n--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n--b\r\nContent-Type: application/octet-stream\r\n")
	if part > 0 {
		b.WriteString("Content-Disposition: attachment; filename=\"" + words(part) + "\"\r\n")
	}
	b.WriteString("\r\ndata\r\n--b--\r\n")
	return []byte(b.String())
}

// At most 1000 encoded words ("=?") in the header field values of a message,
// the top-level header and every entity header together.
func TestParseEncodedWordLimit(t *testing.T) {
	for _, c := range []struct {
		name      string
		top, part int
	}{
		{"top level", maxEncodedWords, 0},
		{"part filename", 0, maxEncodedWords},
		{"both", maxEncodedWords / 2, maxEncodedWords - maxEncodedWords/2},
	} {
		m, err := Parse(envFrom, envTo, wordsMessage(c.top, c.part))
		if err != nil {
			t.Fatalf("%s, %d words: %v", c.name, maxEncodedWords, err)
		}
		if c.part > 0 && (len(m.Attachments) != 1 || m.Attachments[0].Filename != strings.Repeat("a", c.part)) {
			t.Errorf("%s: attachments %+v", c.name, m.Attachments)
		}
		top, part := c.top, c.part
		if part > 0 {
			part++
		} else {
			top++
		}
		_, err = Parse(envFrom, envTo, wordsMessage(top, part))
		wantMalformed(t, err)
	}
}

// Encoded words written so that the raw value holds no "=?" are counted as
// the decoders see them: quoted-pairs in a parameter, RFC 2231 percent
// encoding and continuations, and comments after an addr-spec, also with
// every character escaped.
func TestParseEncodedWordLimitEscaped(t *testing.T) {
	const word = "=?866?q?a?="
	escapeAll := func(s string) string {
		var b strings.Builder
		for _, c := range s {
			b.WriteString("\\" + string(c))
		}
		return b.String()
	}
	rep := func(n int, w, sep string) string { return strings.TrimSuffix(strings.Repeat(w+sep, n), sep) }
	pct := strings.NewReplacer("=", "%3D", "?", "%3F")
	continuations := func(n int) string { // each word split over two continuations
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "; x*%d=\"=\"; x*%d=\"?866?q?a?= \"", 2*i, 2*i+1)
		}
		return b.String()
	}
	msg := func(top, part string) []byte {
		return []byte("From: alice@example.org\r\nMIME-Version: 1.0\r\n" + top +
			"Content-Type: multipart/mixed; boundary=b\r\n\r\n" +
			"--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
			"--b\r\nContent-Type: application/octet-stream" + part + "\r\n\r\ndata\r\n--b--\r\n")
	}
	shapes := []struct {
		name string
		make func(n int) []byte
	}{
		{"quoted-pair parameter", func(n int) []byte {
			return msg("", "; x=\""+rep(n, "=\\?866?q?a?=", " ")+"\"")
		}},
		{"quoted-pair filename", func(n int) []byte {
			return msg("", "\r\nContent-Disposition: attachment; filename=\""+rep(n, "=\\?866?q?a?=", " ")+"\"")
		}},
		{"rfc 2231", func(n int) []byte {
			return msg("", "; x*=utf-8''"+pct.Replace(rep(n, word, "%20")))
		}},
		{"rfc 2231 continuations", func(n int) []byte {
			return msg("", continuations(n))
		}},
		{"comment", func(n int) []byte {
			return msg("Reply-To: a@b.example ("+rep(n, "=\\?866?q?a?=", " ")+")\r\n", "")
		}},
		{"comment, all escaped", func(n int) []byte {
			return msg("Reply-To: a@b.example ("+rep(n, escapeAll(word), " ")+")\r\n", "")
		}},
	}
	for _, c := range shapes {
		if _, err := Parse(envFrom, envTo, c.make(maxEncodedWords)); err != nil {
			t.Errorf("%s, %d words: %v", c.name, maxEncodedWords, err)
		}
		_, err := Parse(envFrom, envTo, c.make(maxEncodedWords+1))
		var be *bridge.Error
		if !errors.As(err, &be) || be.Text != "Malformed message" {
			t.Errorf("%s, %d words: got %v, want Malformed message", c.name, maxEncodedWords+1, err)
		}
	}
}

// The quoted-pair form at just under 1 MiB is refused before decoding too.
func TestParseEscapedWordFloodAllocation(t *testing.T) {
	raw := []byte("From: alice@example.org\r\nContent-Type: text/plain; x=\"" +
		strings.Repeat("=\\?866?q??= ", (maxHeaderBytes-200)/12) + "\"\r\n\r\nbody\r\n")
	alloc, d, err := parseAlloc(raw)
	t.Logf("quoted-pair word flood: %v, %d MiB allocated, err %v", d, alloc>>20, err)
	wantMalformed(t, err)
	if alloc > 64<<20 {
		t.Errorf("quoted-pair word flood allocated %d MiB", alloc>>20)
	}
}

// A header just under 1 MiB of the shortest encoded words is refused before
// they are decoded: each costs about 40 KiB in the charset conversion.
func TestParseEncodedWordFloodAllocation(t *testing.T) {
	raw := []byte("From: alice@example.org\r\nX-A: " +
		strings.Repeat("=?866?q??=", (maxHeaderBytes-200)/10) + "\r\n\r\nbody\r\n")
	alloc, d, err := parseAlloc(raw)
	t.Logf("encoded word flood: %v, %d MiB allocated, err %v", d, alloc>>20, err)
	wantMalformed(t, err)
	if alloc > 64<<20 {
		t.Errorf("encoded word flood allocated %d MiB", alloc>>20)
	}
}
