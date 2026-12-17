package mime

import (
	"slices"
	"strings"

	"github.com/emersion/go-message/mail"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
)

// parseAddressList parses an address header value. An empty value, an empty
// group such as `undisclosed-recipients:;` and a value that does not parse
// all give nil: the envelope decides delivery, so such a header counts as
// absent.
func parseAddressList(value string) []bridge.Address {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	list, err := mail.ParseAddressList(value)
	if err != nil || len(list) == 0 {
		return nil
	}
	out := make([]bridge.Address, len(list))
	for i, a := range list {
		out[i] = bridge.Address{Name: a.Name, Addr: a.Address}
	}
	return out
}

// splitRecipients derives To, Cc and Bcc from the To and Cc headers and the
// envelope recipients. The envelope decides who receives the message: To and
// Cc keep the header addresses that are also envelope recipients, every other
// envelope recipient is Bcc. Comparison is case-insensitive, and a repeated
// envelope recipient counts once, in its byte-smallest spelling. Bcc is
// sorted by address (byte order).
func splitRecipients(toHdr, ccHdr []bridge.Address, envelope []string) (to, cc, bcc []bridge.Address) {
	// Of duplicates differing only in case, the byte-smallest spelling is
	// kept, so the result does not depend on the order.
	index := make(map[string]int, len(envelope))
	unique := make([]string, 0, len(envelope))
	for _, r := range envelope {
		key := strings.ToLower(r)
		if i, seen := index[key]; !seen {
			index[key] = len(unique)
			unique = append(unique, r)
		} else if r < unique[i] {
			unique[i] = r
		}
	}

	// shown spans both lists: an address in To and Cc stays in To only.
	shown := make(map[string]bool, len(envelope))
	pick := func(hdr []bridge.Address) []bridge.Address {
		var out []bridge.Address
		for _, a := range hdr {
			key := strings.ToLower(a.Addr)
			if _, in := index[key]; in && !shown[key] {
				shown[key] = true
				out = append(out, a)
			}
		}
		return out
	}
	to = pick(toHdr)
	cc = pick(ccHdr)

	for _, r := range unique {
		if !shown[strings.ToLower(r)] {
			bcc = append(bcc, bridge.Address{Addr: r})
		}
	}
	// Sorted, so a retry with the recipients in another order sends the same
	// request, matching the message hash (sorted recipients).
	slices.SortFunc(bcc, func(a, b bridge.Address) int { return strings.Compare(a.Addr, b.Addr) })
	return to, cc, bcc
}
