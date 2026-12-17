package smtpd

import (
	"errors"
	"strings"
	"testing"

	"github.com/emersion/go-smtp"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
)

func TestReplyFor(t *testing.T) {
	tests := []struct {
		class bridge.Class
		code  int
		ec    smtp.EnhancedCode
	}{
		{bridge.ClassAuthRejected, 535, smtp.EnhancedCode{5, 7, 8}},
		{bridge.ClassNotPermitted, 550, smtp.EnhancedCode{5, 7, 1}},
		{bridge.ClassInvalidMessage, 550, smtp.EnhancedCode{5, 6, 0}},
		{bridge.ClassTooLarge, 552, smtp.EnhancedCode{5, 3, 4}},
		{bridge.ClassDuplicateInProgress, 451, smtp.EnhancedCode{4, 7, 0}},
		{bridge.ClassDuplicateRefused, 550, smtp.EnhancedCode{5, 7, 0}},
		{bridge.ClassRateLimited, 451, smtp.EnhancedCode{4, 7, 1}},
		{bridge.ClassUnavailable, 451, smtp.EnhancedCode{4, 3, 0}},
		{bridge.ClassUnreachable, 451, smtp.EnhancedCode{4, 4, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.class.String(), func(t *testing.T) {
			got := replyFor(&bridge.Error{Class: tt.class, Text: "Some text", Status: 418})
			if got.Code != tt.code || got.EnhancedCode != tt.ec {
				t.Fatalf("reply = %d %v, want %d %v", got.Code, got.EnhancedCode, tt.code, tt.ec)
			}
			if got.Message != "Some text" {
				t.Fatalf("message = %q, want %q", got.Message, "Some text")
			}
		})
	}

	t.Run("text is sanitised", func(t *testing.T) {
		got := replyFor(&bridge.Error{Class: bridge.ClassInvalidMessage, Text: "bad\r\n250 2.0.0 fake"})
		if strings.ContainsAny(got.Message, "\r\n") {
			t.Fatalf("message = %q, want one line", got.Message)
		}
	})
	t.Run("empty text gets a generic one", func(t *testing.T) {
		got := replyFor(&bridge.Error{Class: bridge.ClassRateLimited})
		if got.Message == "" {
			t.Fatal("message is empty")
		}
	})
	t.Run("wrapped bridge error", func(t *testing.T) {
		got := replyFor(errorsJoin(&bridge.Error{Class: bridge.ClassTooLarge, Text: "x"}))
		if got.Code != 552 {
			t.Fatalf("code = %d, want 552", got.Code)
		}
	})
	t.Run("SMTPError returned as it is", func(t *testing.T) {
		in := &smtp.SMTPError{Code: 552, EnhancedCode: smtp.EnhancedCode{5, 3, 4}, Message: "Maximum message size exceeded"}
		if got := replyFor(in); got != in {
			t.Fatalf("reply = %+v, want the same value %+v", got, in)
		}
	})
	t.Run("unclassified error", func(t *testing.T) {
		got := replyFor(errors.New("secret detail"))
		if got.Code != 451 || got.EnhancedCode != (smtp.EnhancedCode{4, 3, 0}) {
			t.Fatalf("reply = %d %v, want 451 4.3.0", got.Code, got.EnhancedCode)
		}
		if strings.Contains(got.Message, "secret") {
			t.Fatalf("message %q leaks the error text", got.Message)
		}
	})
	t.Run("unknown class", func(t *testing.T) {
		got := replyFor(&bridge.Error{Class: bridge.Class(99), Text: "x"})
		if got.Code != 451 || got.EnhancedCode != (smtp.EnhancedCode{4, 3, 0}) {
			t.Fatalf("reply = %d %v, want 451 4.3.0", got.Code, got.EnhancedCode)
		}
	})
}

func errorsJoin(err error) error { return errors.Join(errors.New("context"), err) }

func TestSanitizeReplyText(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"crlf", "a\r\nb", "a b"},
		{"lf and tab", "a\n\tb", "a b"},
		{"non-ascii", "Grüße", "Gr??e"},
		{"control", "a\x00\x7fb", "a b"},
		{"trim", "  a  ", "a"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitizeReplyText(tt.in); got != tt.want {
				t.Fatalf("sanitizeReplyText(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}

	t.Run("ascii only", func(t *testing.T) {
		got := sanitizeReplyText("Grüße\u2028x")
		for i := 0; i < len(got); i++ {
			if got[i] < 0x20 || got[i] > 0x7e {
				t.Fatalf("byte %#x at %d in %q is not printable ASCII", got[i], i, got)
			}
		}
	})
	t.Run("length", func(t *testing.T) {
		got := sanitizeReplyText(strings.Repeat("x", 300))
		if len(got) != 200 {
			t.Fatalf("len = %d, want 200", len(got))
		}
	})
	t.Run("large input", func(t *testing.T) {
		got := sanitizeReplyText(strings.Repeat("ab\r\n", 1<<18)) // 1 MiB
		if len(got) != 200 || strings.ContainsAny(got, "\r\n") {
			t.Fatalf("len = %d, %q", len(got), got[:20])
		}
	})
}
