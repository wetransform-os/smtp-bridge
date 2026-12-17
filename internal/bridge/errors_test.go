package bridge

import (
	"errors"
	"strings"
	"testing"
)

func TestErrorStringHasNoText(t *testing.T) {
	e := &Error{Class: ClassInvalidMessage, Text: "secret@example.org bad", Status: 422}
	if strings.Contains(e.Error(), "secret@") {
		t.Fatal("Error() leaks Text")
	}
	if !strings.Contains(e.Error(), "invalid_message") || !strings.Contains(e.Error(), "422") {
		t.Fatalf("Error() lacks class or status: %q", e.Error())
	}
}

func TestInvalid(t *testing.T) {
	e := Invalid("nope")
	if e.Class != ClassInvalidMessage || e.Text != "nope" {
		t.Fatalf("got %+v", e)
	}
	var target *Error
	if !errors.As(error(e), &target) {
		t.Fatal("not an *Error")
	}
}

func TestClassString(t *testing.T) {
	want := map[Class]string{
		ClassAuthRejected:        "auth_rejected",
		ClassNotPermitted:        "not_permitted",
		ClassInvalidMessage:      "invalid_message",
		ClassTooLarge:            "too_large",
		ClassDuplicateInProgress: "duplicate_in_progress",
		ClassDuplicateRefused:    "duplicate_refused",
		ClassRateLimited:         "rate_limited",
		ClassUnavailable:         "unavailable",
		ClassUnreachable:         "unreachable",
	}
	for c, s := range want {
		if c.String() != s {
			t.Errorf("%d: got %q want %q", c, c.String(), s)
		}
	}
}
