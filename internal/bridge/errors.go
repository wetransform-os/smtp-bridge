package bridge

import (
	"errors"
	"fmt"
)

// Class is the failure category of a send, used to pick the SMTP reply and
// for logs.
type Class int

// Failure classes.
const (
	ClassAuthRejected Class = iota + 1
	ClassNotPermitted
	ClassInvalidMessage
	ClassTooLarge
	ClassDuplicateInProgress
	ClassDuplicateRefused
	ClassRateLimited
	ClassUnavailable
	ClassUnreachable
)

// String returns the class name used in logs.
func (c Class) String() string {
	switch c {
	case ClassAuthRejected:
		return "auth_rejected"
	case ClassNotPermitted:
		return "not_permitted"
	case ClassInvalidMessage:
		return "invalid_message"
	case ClassTooLarge:
		return "too_large"
	case ClassDuplicateInProgress:
		return "duplicate_in_progress"
	case ClassDuplicateRefused:
		return "duplicate_refused"
	case ClassRateLimited:
		return "rate_limited"
	case ClassUnavailable:
		return "unavailable"
	case ClassUnreachable:
		return "unreachable"
	default:
		return fmt.Sprintf("class(%d)", int(c))
	}
}

// Error is a classified send failure.
type Error struct {
	Class      Class
	Text       string   // whole SMTP reply text, goes to the app only
	Status     int      // provider HTTP status, 0 if none
	Code       string   // provider error code, may be empty
	Reason     string   // provider 409 reason, may be empty
	Fields     []string // names of failing fields
	RetryAfter string
	// Cause is the transport error behind ClassUnreachable, or behind an
	// error status whose body could not be read, for the log only: it never
	// goes into a reply. A backend must keep the credential out of it.
	Cause error
}

// Error reports class and status only, never Text, so it is safe to log.
func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s (status %d)", e.Class, e.Status)
	}
	return e.Class.String()
}

// Invalid returns a ClassInvalidMessage error with the given reply text.
func Invalid(text string) *Error {
	return &Error{Class: ClassInvalidMessage, Text: text}
}

// ErrBadCredentials is returned by Backend.Authenticate on mismatch.
var ErrBadCredentials = errors.New("bad credentials")
