// Package lettermint implements the Lettermint backend.
package lettermint

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	lm "github.com/lettermint/lettermint-go/v3"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
)

const (
	minBodyChars      = 3
	maxIdempotencyKey = 255
	noSubject         = "(no subject)"
)

// messageIDPattern matches a single RFC 5322 msg-id in angle brackets.
var messageIDPattern = regexp.MustCompile(`^<[^<>\s@]+@[^<>\s@]+>$`)

// buildRequest returns the SDK request and the Idempotency-Key value ("" = send none).
func buildRequest(cfg config.LettermintConfig, msg *bridge.Message) (req lm.SendMailRequest, idempotencyKey string, err error) {
	req.From = msg.From.String()
	req.Subject = msg.Subject
	if req.Subject == "" {
		req.Subject = noSubject
	}
	req.ReplyTo = addressStrings(msg.ReplyTo)

	if err := mapRecipients(&req, msg); err != nil {
		return req, "", err
	}
	if err := mapBodies(&req, msg); err != nil {
		return req, "", err
	}
	req.Attachments = mapAttachments(msg.Attachments)

	req.Route = firstValue(msg.Headers, "X-Lettermint-Route")
	if req.Route == nil && cfg.DefaultRoute != "" {
		req.Route = lm.Ptr(cfg.DefaultRoute)
	}
	if tag := firstValue(msg.Headers, "X-LM-Tag"); tag != nil {
		req.Tag = lm.Value(*tag)
	} else if tag := firstValue(msg.Headers, "X-Tag"); tag != nil {
		req.Tag = lm.Value(*tag)
	}
	req.ScheduledAt = firstValue(msg.Headers, "X-LM-Scheduled-At")
	if v := firstValue(msg.Headers, "X-Lettermint-Sandbox-Result"); v != nil {
		req.SandboxResult = lm.Ptr(lm.SandboxResult(*v))
	}

	if req.Tags, err = parseTags(msg.Headers); err != nil {
		return req, "", err
	}
	if req.Settings, err = parseSettings(msg.Headers); err != nil {
		return req, "", err
	}
	req.Metadata = collectMetadata(msg.Headers)
	req.Headers = collectHeaders(cfg, msg.Headers)

	idempotencyKey = fallbackKey(cfg, msg)
	if v := firstValue(msg.Headers, "Idempotency-Key"); v != nil {
		if validIdempotencyKey(*v) {
			idempotencyKey = *v
		}
	}
	return req, idempotencyKey, nil
}

func fallbackKey(cfg config.LettermintConfig, msg *bridge.Message) string {
	if !cfg.AutoIdempotency {
		return ""
	}
	return "sb-" + hex.EncodeToString(msg.Hash[:])
}

// validIdempotencyKey accepts 1 to 255 printable ASCII characters without spaces.
func validIdempotencyKey(k string) bool {
	if k == "" || len(k) > maxIdempotencyKey {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x21 || k[i] > 0x7e {
			return false
		}
	}
	return true
}

func addressStrings(in []bridge.Address) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i, a := range in {
		out[i] = a.String()
	}
	return out
}

// mapRecipients fills To, CC and BCC. The API needs a "to"; a hidden
// recipient is only moved there when nobody else would see it.
func mapRecipients(req *lm.SendMailRequest, msg *bridge.Message) error {
	to, cc, bcc := addressStrings(msg.To), addressStrings(msg.Cc), addressStrings(msg.Bcc)

	if len(to) == 0 {
		switch {
		case len(cc) > 0:
			to, cc = cc[:1], cc[1:]
		case distinctRecipients(msg) == 1 && len(bcc) > 0:
			to, bcc = bcc[:1], nil
		default:
			return bridge.Invalid("Message needs a visible To or Cc recipient")
		}
	}
	req.To, req.CC, req.BCC = to, nilIfEmpty(cc), nilIfEmpty(bcc)
	return nil
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// distinctRecipients counts the distinct addresses across To, Cc and Bcc,
// compared case-insensitively.
func distinctRecipients(msg *bridge.Message) int {
	seen := map[string]struct{}{}
	for _, list := range [][]bridge.Address{msg.To, msg.Cc, msg.Bcc} {
		for _, a := range list {
			seen[strings.ToLower(a.Addr)] = struct{}{}
		}
	}
	return len(seen)
}

// mapBodies sets text and html, dropping a body shorter than 3 characters.
func mapBodies(req *lm.SendMailRequest, msg *bridge.Message) error {
	if msg.Text != nil && utf8.RuneCountInString(*msg.Text) >= minBodyChars {
		req.Text = lm.Value(*msg.Text)
	}
	if msg.HTML != nil && utf8.RuneCountInString(*msg.HTML) >= minBodyChars {
		req.HTML = lm.Value(*msg.HTML)
	}
	if _, ok := req.Text.Get(); !ok {
		if _, ok := req.HTML.Get(); !ok {
			return bridge.Invalid("Message body empty or too short")
		}
	}
	return nil
}

func mapAttachments(in []bridge.Attachment) []lm.MessageAttachmentInput {
	if len(in) == 0 {
		return nil
	}
	out := make([]lm.MessageAttachmentInput, len(in))
	for i, a := range in {
		o := lm.MessageAttachmentInput{
			Filename: a.Filename,
			Content:  base64.StdEncoding.EncodeToString(a.Data),
		}
		if o.Filename == "" {
			o.Filename = fmt.Sprintf("attachment-%d", i+1)
		}
		if a.ContentType != "" {
			o.ContentType = lm.Value(a.ContentType)
		}
		if a.ContentID != "" {
			o.ContentID = lm.Value(a.ContentID)
		}
		out[i] = o
	}
	return out
}

// firstValue returns the value of the first header with the given name
// (case-insensitive), trimmed; nil when absent or empty.
func firstValue(hs []bridge.Header, name string) *string {
	for _, h := range hs {
		if strings.EqualFold(h.Name, name) {
			if v := strings.TrimSpace(h.Value); v != "" {
				return &v
			}
			return nil
		}
	}
	return nil
}

// parseTags reads every X-LM-Tags header: "name=value, name=value".
func parseTags(hs []bridge.Header) ([]lm.MessageTagInput, error) {
	var tags []lm.MessageTagInput
	for _, h := range hs {
		if !strings.EqualFold(h.Name, "X-LM-Tags") {
			continue
		}
		for _, item := range strings.Split(h.Value, ",") {
			name, value, ok := strings.Cut(item, "=")
			name, value = strings.TrimSpace(name), strings.TrimSpace(value)
			if !ok || name == "" || value == "" {
				return nil, bridge.Invalid("Invalid X-LM-Tags header")
			}
			tags = append(tags, lm.MessageTagInput{Name: name, Value: value})
		}
	}
	return tags, nil
}

// parseSettings reads the X-LM-Override-* headers.
func parseSettings(hs []bridge.Header) (*lm.SendMailRequestSettings, error) {
	var s lm.SendMailRequestSettings
	set := false
	for _, h := range hs {
		const p = "x-lm-override-"
		lower := strings.ToLower(h.Name)
		if !strings.HasPrefix(lower, p) {
			continue
		}
		suffix := h.Name[len(p):]
		value := strings.ToLower(strings.TrimSpace(h.Value))
		switch lower[len(p):] {
		case "track-opens", "track-clicks":
			var b bool
			switch value {
			case "true", "1":
				b = true
			case "false", "0":
			default:
				return nil, bridge.Invalid("Invalid X-LM-Override-" + suffix + " header")
			}
			if lower[len(p):] == "track-opens" {
				s.TrackOpens = &b
			} else {
				s.TrackClicks = &b
			}
		case "tls":
			switch lm.TlsPolicy(value) {
			case lm.TlsPolicyEnforced, lm.TlsPolicyOpportunistic:
				s.TLS = lm.Ptr(lm.TlsPolicy(value))
			default:
				return nil, bridge.Invalid("Invalid X-LM-Override-" + suffix + " header")
			}
		default:
			continue
		}
		set = true
	}
	if !set {
		return nil, nil
	}
	return &s, nil
}

// collectMetadata reads X-LM-Metadata-<key> and X-Metadata-<key>. The
// first header of a key wins within a form, and the X-LM- form wins over
// the plain one.
func collectMetadata(hs []bridge.Header) map[string]string {
	var out map[string]string
	add := func(prefix string, overwrite bool) {
		seen := map[string]bool{}
		for _, h := range hs {
			if len(h.Name) <= len(prefix) || !strings.EqualFold(h.Name[:len(prefix)], prefix) {
				continue
			}
			key := h.Name[len(prefix):]
			if seen[key] {
				continue
			}
			seen[key] = true
			if out == nil {
				out = map[string]string{}
			}
			if _, exists := out[key]; exists && !overwrite {
				continue
			}
			out[key] = h.Value
		}
	}
	add("X-Metadata-", false)
	add("X-LM-Metadata-", true)
	return out
}

// controlHeaders are mapped to fields (or to the HTTP header) and never forwarded.
var controlHeaders = map[string]bool{
	"x-tag":           true,
	"idempotency-key": true,
	"message-id":      true, // handled separately
}

// collectHeaders builds the forwarded header map.
func collectHeaders(cfg config.LettermintConfig, hs []bridge.Header) map[string]string {
	var order []string              // lower-case names in first-seen order
	spelling := map[string]string{} // first spelling of each name
	values := map[string][]string{}

	messageIDs := 0
	var messageID string
	for _, h := range hs {
		lower := strings.ToLower(h.Name)
		switch {
		case lower == "message-id":
			messageIDs++
			messageID = strings.TrimSpace(h.Value)
			continue
		case controlHeaders[lower],
			strings.HasPrefix(lower, "x-lm-"),
			strings.HasPrefix(lower, "x-lettermint-"),
			strings.HasPrefix(lower, "x-metadata-"):
			continue
		case !validHeaderName(h.Name):
			continue
		}
		if _, seen := values[lower]; !seen {
			order = append(order, lower)
			spelling[lower] = h.Name
		}
		values[lower] = append(values[lower], h.Value)
	}

	result := map[string]string{}
	for _, lower := range order {
		result[spelling[lower]] = strings.Join(values[lower], ", ")
	}
	if cfg.PreserveMessageID && messageIDs == 1 && messageIDPattern.MatchString(messageID) {
		result["Message-ID"] = messageID
		result["X-LM-Preserve-Message-ID"] = "true"
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// validHeaderName reports whether name is printable ASCII without a colon.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x21 || name[i] > 0x7e || name[i] == ':' {
			return false
		}
	}
	return true
}
