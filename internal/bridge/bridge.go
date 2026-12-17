// Package bridge defines the provider-independent core types of the SMTP bridge.
package bridge

import (
	"context"
	"net/mail"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Address is an email address with an optional display name.
type Address struct{ Name, Addr string }

// String renders `Name <addr>`, or `addr` when Name is empty. Addr holds the
// local part unquoted (as net/mail and the SMTP library give it); it is quoted
// the way net/mail does when needed, in both forms. An address without `@`
// (RCPT TO:<postmaster>) or with a character net/mail's quoting drops (a C0
// control other than tab, or DEL) is written as given: the quoting would name
// another mailbox. A tab or a C1 control is kept by the quoting.
//
// A name of printable ASCII is always quoted, as net/mail does. Any other
// name is written as raw UTF-8 (RFC 6532), never as an RFC 2047 encoded word,
// since the provider's JSON API takes UTF-8: as it is when it needs no
// quoting, otherwise as a quoted string with `\` and `"` escaped. Control
// characters (CR, LF, tab, DEL, C1) in the name become spaces first, so a
// decoded name can never break the header line; a name of nothing else
// counts as none.
func (a Address) String() string {
	addr := addrSpec(a.Addr)
	name := StripControl(a.Name)
	if strings.TrimSpace(name) == "" {
		return addr
	}
	if !isPrintableASCII(name) && !needsQuoting(name) {
		return name + " <" + addr + ">"
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range name {
		if r == '\\' || r == '"' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteString(`" <`)
	b.WriteString(addr)
	b.WriteByte('>')
	return b.String()
}

// addrSpec formats an address the way net/mail does (local part quoted when
// needed), without angle brackets. One without `@` or with a character the
// quoting drops (C0 controls other than tab, DEL) is returned as given.
func addrSpec(addr string) string {
	if !strings.Contains(addr, "@") || strings.ContainsFunc(addr, droppedByQuoting) {
		return addr
	}
	s := (&mail.Address{Address: addr}).String()
	return strings.TrimSuffix(strings.TrimPrefix(s, "<"), ">")
}

// droppedByQuoting reports the characters net/mail's quoteString leaves out.
func droppedByQuoting(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f }

// StripControl replaces every control character (CR, LF, tab, NUL, DEL, C1)
// with a space. Decoded header text (encoded words, RFC 2231 parameters) may
// carry them; the provider's API must never see them raw.
func StripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c != ' ' && (c < 0x21 || c > 0x7e) {
			return false
		}
	}
	return true
}

// needsQuoting reports whether a display name is not a plain phrase: words
// of atext or non-ASCII characters, separated by single spaces.
func needsQuoting(s string) bool {
	if strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ") || strings.Contains(s, "  ") || !utf8.ValidString(s) {
		return true
	}
	for i := 0; i < len(s); i++ { // bytes of multi-byte characters are >= RuneSelf
		if c := s[i]; c != ' ' && c < utf8.RuneSelf && !isAtext(c) {
			return true
		}
	}
	return false
}

func isAtext(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' ||
		strings.IndexByte("!#$%&'*+-/=?^_`{|}~", c) >= 0
}

// Header is a single message header field.
type Header struct{ Name, Value string }

// Attachment is a decoded message attachment.
type Attachment struct {
	Filename, ContentType, ContentID string // ContentID without angle brackets
	Data                             []byte // decoded content
}

// Message is a parsed submission.
type Message struct {
	EnvelopeFrom string
	EnvelopeTo   []string // as given in RCPT TO, in order
	From         Address
	To, Cc, Bcc  []Address
	ReplyTo      []Address
	Subject      string
	Text, HTML   *string // nil when absent
	Attachments  []Attachment
	Headers      []Header // not consumed by the core; order and repeats kept
	Raw          []byte
	Hash         [32]byte // HashMessage(EnvelopeFrom, EnvelopeTo, Raw)
}

// Limits are the submission limits a backend imposes.
type Limits struct {
	MaxRecipients   int
	MaxMessageBytes int64
}

// Credential identifies the authenticated sender towards a backend.
type Credential interface{ Fingerprint() string }

// Result is the outcome of an accepted send.
type Result struct {
	MessageID string // "" when the provider accepted but gave no readable id
	Status    int    // provider HTTP status of the accepted request
}

// Backend sends messages through a provider.
type Backend interface {
	Name() string
	Authenticate(username, password string) (Credential, error) // ErrBadCredentials on mismatch
	Limits() Limits
	Send(ctx context.Context, cred Credential, msg *Message) (Result, error) // error is *Error
}
