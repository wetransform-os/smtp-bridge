package smtpd

import (
	"errors"
	"strings"

	"github.com/emersion/go-smtp"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
)

const maxReplyText = 200

// Replies the core sends itself.
var (
	replyAuthInvalid = &smtp.SMTPError{Code: 535, EnhancedCode: smtp.EnhancedCode{5, 7, 8}, Message: "Authentication credentials invalid"}
	replyAuthTemp    = &smtp.SMTPError{Code: 454, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "Temporary authentication failure"}
	replyAuthNeeded  = &smtp.SMTPError{Code: 530, EnhancedCode: smtp.EnhancedCode{5, 7, 0}, Message: "Authentication required"}
	replyBusy        = &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 1}, Message: "Server busy, retry later"}
	replyShutdown    = &smtp.SMTPError{Code: 421, EnhancedCode: smtp.EnhancedCode{4, 3, 2}, Message: "Service shutting down"}
	replyPanic       = &smtp.SMTPError{Code: 421, EnhancedCode: smtp.EnhancedCode{4, 0, 0}, Message: "Internal server error"} // what go-smtp answers after a panic
	replyReadFailed  = &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "Message data not received, retry later"}
	replyLineTooLong = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "Line too long"}
	replyBadRcpt     = &smtp.SMTPError{Code: 501, EnhancedCode: smtp.EnhancedCode{5, 1, 3}, Message: "Bad recipient address"}
)

// classReplies maps a failure class to its reply code, enhanced code and the
// text used when the backend supplied none (the spec's backend seam table).
var classReplies = map[bridge.Class]smtp.SMTPError{
	bridge.ClassAuthRejected:        {Code: 535, EnhancedCode: smtp.EnhancedCode{5, 7, 8}, Message: "Authentication rejected by the provider"},
	bridge.ClassNotPermitted:        {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Not permitted"},
	bridge.ClassInvalidMessage:      {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: "Malformed message"},
	bridge.ClassTooLarge:            {Code: 552, EnhancedCode: smtp.EnhancedCode{5, 3, 4}, Message: "Message too large"},
	bridge.ClassDuplicateInProgress: {Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "Duplicate in progress, retry later"},
	bridge.ClassDuplicateRefused:    {Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 0}, Message: "Duplicate refused"},
	bridge.ClassRateLimited:         {Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 1}, Message: "Rate limited, retry later"},
	bridge.ClassUnavailable:         {Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "Provider temporarily unavailable, retry later"},
	bridge.ClassUnreachable:         {Code: 451, EnhancedCode: smtp.EnhancedCode{4, 4, 1}, Message: "Upstream unreachable"},
}

// replyFor turns a send error into the SMTP reply. An *smtp.SMTPError is
// returned as it is; a *bridge.Error gets its class's codes and its own text,
// sanitised; anything else (and an unknown class) is treated as provider
// unavailable with a generic text, never the error's own text.
func replyFor(err error) *smtp.SMTPError {
	var se *smtp.SMTPError
	if errors.As(err, &se) {
		return se
	}
	r := classReplies[bridge.ClassUnavailable]
	var be *bridge.Error
	if errors.As(err, &be) {
		if cr, ok := classReplies[be.Class]; ok {
			r = cr
			if text := sanitizeReplyText(be.Text); text != "" {
				r.Message = text
			}
		}
	}
	return &r
}

// sanitizeReplyText reduces s to one line of printable ASCII of at most 200
// characters: control characters (CR and LF included) become spaces, runs
// of spaces collapse, other non-ASCII characters become '?', and the result
// is trimmed. It stops reading once the limit is reached, so a large input
// costs no more than a short one.
func sanitizeReplyText(s string) string {
	var b strings.Builder
	b.Grow(min(len(s), maxReplyText))
	space := false
	for _, r := range s {
		if b.Len() >= maxReplyText {
			break
		}
		switch {
		case r == ' ' || r < 0x20 || r == 0x7f:
			space = b.Len() > 0
			continue
		case r > 0x7e:
			r = '?'
		}
		if space {
			b.WriteByte(' ')
			space = false
			if b.Len() >= maxReplyText {
				break
			}
		}
		b.WriteRune(r)
	}
	return strings.TrimRight(b.String(), " ")
}
