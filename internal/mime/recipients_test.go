package mime

import (
	"slices"
	"testing"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
)

func addrs(list []bridge.Address) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.Addr)
	}
	return out
}

func TestSplitRecipients(t *testing.T) {
	cases := []struct {
		name         string
		to, cc       string
		envelope     []string
		wantTo       []string
		wantCc       []string
		wantBcc      []string
		wantToNames  []string
		wantBccNames []string
	}{
		{name: "to cc and hidden", to: "a@example.org, b@example.org", cc: "c@example.org",
			envelope: []string{"a@example.org", "b@example.org", "c@example.org", "d@example.org"},
			wantTo:   []string{"a@example.org", "b@example.org"}, wantCc: []string{"c@example.org"},
			wantBcc: []string{"d@example.org"}},
		{name: "case insensitive", to: "A@Example.ORG",
			envelope: []string{"a@example.org"},
			wantTo:   []string{"A@Example.ORG"}},
		{name: "duplicate envelope entries", to: "a@example.org",
			envelope: []string{"a@example.org", "a@example.org"},
			wantTo:   []string{"a@example.org"}},
		{name: "duplicate envelope entries differing in case", to: "a@example.org",
			envelope: []string{"a@example.org", "A@EXAMPLE.ORG", "b@example.org", "B@example.org"},
			wantTo:   []string{"a@example.org"}, wantBcc: []string{"B@example.org"}}, // byte-smallest spelling
		{name: "empty group", to: "undisclosed-recipients:;",
			envelope: []string{"a@example.org", "b@example.org"},
			wantBcc:  []string{"a@example.org", "b@example.org"}},
		{name: "unparseable to", to: "this is, not <an address",
			envelope: []string{"a@example.org"},
			wantBcc:  []string{"a@example.org"}},
		{name: "list address not in envelope", to: "list@example.org",
			envelope: []string{"a@example.org", "b@example.org"},
			wantBcc:  []string{"a@example.org", "b@example.org"}},
		{name: "header address not in envelope", to: "a@example.org, b@example.org",
			envelope: []string{"a@example.org"},
			wantTo:   []string{"a@example.org"}},
		{name: "address in both to and cc stays in to only", to: "a@example.org", cc: "A@example.org, b@example.org",
			envelope: []string{"a@example.org", "b@example.org"},
			wantTo:   []string{"a@example.org"}, wantCc: []string{"b@example.org"}},
		{name: "display names kept for to", to: `"Doe, Jane" <a@example.org>`,
			envelope: []string{"a@example.org"},
			wantTo:   []string{"a@example.org"}, wantToNames: []string{"Doe, Jane"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			to, cc, bcc := splitRecipients(parseAddressList(c.to), parseAddressList(c.cc), c.envelope)
			if got := addrs(to); !slices.Equal(got, c.wantTo) && (len(got)+len(c.wantTo) > 0) {
				t.Errorf("To: got %v want %v", got, c.wantTo)
			}
			if got := addrs(cc); !slices.Equal(got, c.wantCc) && (len(got)+len(c.wantCc) > 0) {
				t.Errorf("Cc: got %v want %v", got, c.wantCc)
			}
			if got := addrs(bcc); !slices.Equal(got, c.wantBcc) && (len(got)+len(c.wantBcc) > 0) {
				t.Errorf("Bcc: got %v want %v", got, c.wantBcc)
			}
			if c.wantToNames != nil && (len(to) == 0 || to[0].Name != c.wantToNames[0]) {
				t.Errorf("To name: got %+v want %v", to, c.wantToNames)
			}
		})
	}
}

func TestParseAddressList(t *testing.T) {
	if got := parseAddressList(""); got != nil {
		t.Errorf("empty: %v", got)
	}
	if got := parseAddressList("garbage <"); got != nil {
		t.Errorf("garbage: %v", got)
	}
	got := parseAddressList("A <a@example.org>, b@example.org")
	if len(got) != 2 || got[0].Name != "A" || got[1].Addr != "b@example.org" {
		t.Errorf("got %+v", got)
	}
}

// Bcc is sorted by address, so it does not depend on the envelope order, just
// as the message hash (and the fallback idempotency key) does not.
func TestSplitRecipientsBccIndependentOfEnvelopeOrder(t *testing.T) {
	to := parseAddressList("a@example.org")
	_, _, bcc1 := splitRecipients(to, nil, []string{"d@example.org", "a@example.org", "c@example.com", "b@example.org"})
	_, _, bcc2 := splitRecipients(to, nil, []string{"b@example.org", "c@example.com", "a@example.org", "d@example.org"})
	want := []string{"b@example.org", "c@example.com", "d@example.org"}
	if !slices.Equal(addrs(bcc1), want) || !slices.Equal(addrs(bcc2), want) {
		t.Errorf("bcc %v and %v, want %v", addrs(bcc1), addrs(bcc2), want)
	}
}

// Of duplicates differing only in case, the byte-smallest spelling is kept,
// whatever the order.
func TestSplitRecipientsDuplicateSpellingIndependentOfOrder(t *testing.T) {
	_, _, bcc1 := splitRecipients(nil, nil, []string{"X@example.com", "x@example.com", "b@example.com"})
	_, _, bcc2 := splitRecipients(nil, nil, []string{"x@example.com", "b@example.com", "X@example.com"})
	want := []string{"X@example.com", "b@example.com"}
	if !slices.Equal(addrs(bcc1), want) || !slices.Equal(addrs(bcc2), want) {
		t.Errorf("bcc %v and %v, want %v", addrs(bcc1), addrs(bcc2), want)
	}
}
