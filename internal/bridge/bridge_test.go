package bridge

import "testing"

func TestAddressString(t *testing.T) {
	cases := []struct {
		in   Address
		want string
	}{
		{Address{Addr: "a@example.org"}, "a@example.org"},
		{Address{Name: "Jane Doe", Addr: "a@example.org"}, `"Jane Doe" <a@example.org>`},
		{Address{Name: `Jane "JD" Doe`, Addr: "a@example.org"}, `"Jane \"JD\" Doe" <a@example.org>`},
		// Non-ASCII names go out as raw UTF-8, never as RFC 2047 encoded words:
		// the JSON API takes UTF-8.
		{Address{Name: "Jörg", Addr: "a@example.org"}, "Jörg <a@example.org>"},
		{Address{Name: "Jörg Müller", Addr: "a@example.org"}, "Jörg Müller <a@example.org>"},
		{Address{Name: "Müller, Jörg", Addr: "a@example.org"}, `"Müller, Jörg" <a@example.org>`},
		{Address{Name: `Jörg "J" \ M`, Addr: "a@example.org"}, `"Jörg \"J\" \\ M" <a@example.org>`},
		{Address{Name: "Jörg ", Addr: "a@example.org"}, `"Jörg " <a@example.org>`},
		// Control characters (CR, LF, tab, NUL, DEL, C1) become spaces: never
		// raw in a header value.
		{Address{Name: "Jane\r\nBcc: x@evil.example", Addr: "a@example.org"}, `"Jane  Bcc: x@evil.example" <a@example.org>`},
		{Address{Name: "Jörg\r\nBcc: x@evil.example", Addr: "a@example.org"}, `"Jörg  Bcc: x@evil.example" <a@example.org>`},
		{Address{Name: "Jane\tDoe", Addr: "a@example.org"}, `"Jane Doe" <a@example.org>`},
		{Address{Name: "Jörg\u0085\x7fMüller", Addr: "a@example.org"}, `"Jörg  Müller" <a@example.org>`},
		{Address{Name: "\r\n\x00\t", Addr: "a@example.org"}, "a@example.org"},
		// A local part that needs quoting is quoted, with or without a name;
		// Addr holds it unquoted, as the parser and the SMTP library give it.
		{Address{Addr: "a b@example.org"}, `"a b"@example.org`},
		{Address{Addr: `a"b@example.org`}, `"a\"b"@example.org`},
		{Address{Name: "Jane", Addr: "a b@example.org"}, `"Jane" <"a b"@example.org>`},
		{Address{Name: "Jörg", Addr: "a b@example.org"}, `Jörg <"a b"@example.org>`},
		{Address{Addr: "jörg@example.org"}, "jörg@example.org"},
		// RCPT TO:<postmaster> has no domain; it stays as given.
		{Address{Addr: "postmaster"}, "postmaster"},
		// An address with a control character is never altered: net/mail's
		// quoting would drop the character and name a different mailbox.
		{Address{Addr: "a\x01b@example.org"}, "a\x01b@example.org"},
		{Address{Addr: "a\x7fb c@example.org"}, "a\x7fb c@example.org"},
		{Address{Name: "Jane", Addr: "a\x01b@example.org"}, "\"Jane\" <a\x01b@example.org>"},
		{Address{Name: "Jörg", Addr: "a\x01b@example.org"}, "Jörg <a\x01b@example.org>"},
		{Address{Name: "Müller, Jörg", Addr: "a\x00b@example.org"}, "\"Müller, Jörg\" <a\x00b@example.org>"},
		// A tab and C1 controls are kept by net/mail's quoting, so such an
		// address is quoted as usual.
		{Address{Addr: "a\tb c@example.org"}, "\"a\tb c\"@example.org"},
		{Address{Name: "Jane", Addr: "a\tb c@example.org"}, "\"Jane\" <\"a\tb c\"@example.org>"},
		{Address{Addr: "a\u0085 b@example.org"}, "\"a\u0085 b\"@example.org"},
		{Address{Name: "Jörg", Addr: "a\u0085 b@example.org"}, "Jörg <\"a\u0085 b\"@example.org>"},
	}
	for _, c := range cases {
		if got := c.in.String(); got != c.want {
			t.Errorf("got %q want %q", got, c.want)
		}
	}
}

func TestStripControl(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain text", "plain text"},
		{"Grüße", "Grüße"},
		{"a\r\nBcc: x@evil.example", "a  Bcc: x@evil.example"},
		{"a\tb\x00c\x7fd\u0085e", "a b c d e"},
		{"", ""},
	}
	for _, c := range cases {
		if got := StripControl(c.in); got != c.want {
			t.Errorf("StripControl(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
