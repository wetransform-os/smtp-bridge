// Package mime parses RFC 5322 / MIME submissions into the neutral
// bridge.Message.
package mime

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // charset decoders for message bodies and headers
	"github.com/emersion/go-message/textproto"
	"golang.org/x/text/encoding/charmap"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
)

const (
	textMalformed = "Malformed message"
	textFrom      = "Message needs exactly one From address"

	warnLegacy8Bit  = "8-bit text that is not UTF-8 (charset absent, us-ascii or utf-8) decoded as Windows-1252"
	warnInvalidUTF8 = "invalid bytes in UTF-8 text (charset absent, us-ascii or utf-8) replaced with U+FFFD"
)

// droppedHeaders are not passed on in Message.Headers: the core uses them
// itself or the provider generates them. Every Content-* header is dropped as
// well.
var droppedHeaders = map[string]bool{
	"from": true, "to": true, "cc": true, "bcc": true, "resent-bcc": true, "reply-to": true,
	"subject": true, "date": true, "mime-version": true,
	"received": true, "return-path": true,
}

// Parse never touches the network. Errors are *bridge.Error with ClassInvalidMessage.
func Parse(envelopeFrom string, envelopeTo []string, raw []byte) (*bridge.Message, error) {
	msg, _, err := ParseWithWarnings(envelopeFrom, envelopeTo, raw)
	return msg, err
}

// ParseWithWarnings is Parse, and also returns warnings for logging (at most
// maxWarnings distinct ones, then a note that more were dropped): for parts
// treated as attachments without a disposition, and once each when text that
// is not valid UTF-8 and declares no other charset was kept as UTF-8 with its
// invalid sequences replaced, or decoded as Windows-1252 (see legacy).
// Warnings contain no message content.
func ParseWithWarnings(envelopeFrom string, envelopeTo []string, raw []byte) (*bridge.Message, []string, error) {
	budget := newHeaderBudget() // shared by every header of the message
	br := bufio.NewReader(newHeaderGuard(bytes.NewReader(normalizeLineEndings(raw)), budget))
	th, err := textproto.ReadHeader(br)
	if err != nil {
		return nil, nil, bridge.Invalid(textMalformed)
	}
	header := message.Header{Header: th}
	w := &walker{budget: budget, wordsLeft: maxEncodedWords}
	if !w.countWords(header) {
		return nil, nil, bridge.Invalid(textMalformed)
	}

	msg := &bridge.Message{
		EnvelopeFrom: envelopeFrom,
		EnvelopeTo:   envelopeTo,
		Raw:          raw,
		Hash:         bridge.HashMessage(envelopeFrom, envelopeTo, raw),
	}

	w.msg = msg
	var toList, ccList, replyList, fromList []bridge.Address
	fromCount := 0
	subjectSeen := false
	for f := header.Fields(); f.Next(); {
		key := strings.ToLower(f.Key())
		if strings.HasPrefix(key, "content-") {
			continue // the walker reads these; never forwarded
		}
		fv := f.Value()
		repaired := !utf8.ValidString(fv)
		if repaired {
			fv = w.legacy(fv)
		}
		switch key {
		case "from":
			fromCount++
			fromList = addressLine(fv, repaired)
		case "to":
			toList = append(toList, addressLine(fv, repaired)...)
		case "cc":
			ccList = append(ccList, addressLine(fv, repaired)...)
		case "reply-to":
			replyList = append(replyList, addressLine(fv, repaired)...)
		case "subject":
			if !subjectSeen {
				subjectSeen = true
				s, err := decodeText(fv)
				if err != nil {
					return nil, nil, bridge.Invalid(textMalformed)
				}
				msg.Subject = bridge.StripControl(s)
			}
		}
		if droppedHeaders[key] {
			continue
		}
		value, err := decodeText(fv)
		if err != nil {
			value = fv // undecodable header text is passed on as it is
		}
		msg.Headers = append(msg.Headers, bridge.Header{Name: originalName(f), Value: bridge.StripControl(value)})
	}

	if fromCount != 1 || len(fromList) != 1 {
		return nil, nil, bridge.Invalid(textFrom)
	}
	msg.From = fromList[0]
	msg.ReplyTo = replyList
	msg.To, msg.Cc, msg.Bcc = splitRecipients(toList, ccList, envelopeTo)

	err = w.walk(header, br, 0)
	if err != nil {
		return nil, nil, err
	}
	return msg, w.result(), nil
}

// addressLine parses one line of an address header on its own, so a line
// can never change how another is read; a line that does not parse gives
// nil. An address is never guessed: when the line was repaired by legacy and
// an addr-spec of the parsed list holds a non-ASCII character, which then
// came from the repair, the whole line gives nil. Display names keep the
// repair.
func addressLine(value string, repaired bool) []bridge.Address {
	list := parseAddressList(value)
	if repaired {
		for _, a := range list {
			for i := 0; i < len(a.Addr); i++ {
				if a.Addr[i] >= utf8.RuneSelf {
					return nil
				}
			}
		}
	}
	return list
}

// normalizeLineEndings turns bare LF into CRLF for parsing. The caller keeps
// the original bytes for Raw and Hash.
func normalizeLineEndings(raw []byte) []byte {
	var out bytes.Buffer
	changed := false
	for i, b := range raw {
		if b == '\n' && (i == 0 || raw[i-1] != '\r') {
			if !changed {
				out.Grow(len(raw) + 64)
				out.Write(raw[:i])
				changed = true
			}
			out.WriteByte('\r')
		}
		if changed {
			out.WriteByte(b)
		}
	}
	if !changed {
		return raw
	}
	return out.Bytes()
}

const (
	// maxDepth bounds multipart nesting.
	maxDepth = 20
	// maxParts bounds the entities below the top level, multipart containers
	// included, across the whole message.
	maxParts = 1000
	// maxWarnings bounds the distinct warnings per message; warnSuppressed
	// follows them when more were dropped.
	maxWarnings    = 10
	warnSuppressed = "further warnings suppressed"
	// maxWarnType caps the sender-controlled content type in a warning.
	maxWarnType = 100
)

// walker collects the body and attachments of a message. It reads the MIME
// tree itself instead of using mail.Reader, because that decodes the charset
// of every text/* part: right for bodies, wrong for attachments, whose bytes
// must reach the provider as sent (transfer-decoded only).
type walker struct {
	msg        *bridge.Message
	warnings   []string
	suppressed bool          // a warning was dropped by maxWarnings
	parts      int           // entities seen below the top level
	budget     *headerBudget // see maxHeaderFields and maxHeaderBytes
	wordsLeft  int           // see maxEncodedWords
}

// countWords counts the encoded words in the field values of h against
// maxEncodedWords and reports whether the budget still holds. It counts what
// the decoders see: net/mail and mime.ParseMediaType remove backslashes
// (comments, quoted-pairs) before decoding, so they are removed here too, and
// for Content-Type and Content-Disposition the parameter values after RFC 2231
// decoding and joining count when they hold more words than the field text.
func (w *walker) countWords(h message.Header) bool {
	for f := h.Fields(); f.Next(); {
		v := f.Value()
		n := strings.Count(v, "=?")
		if strings.IndexByte(v, '\\') >= 0 {
			n = strings.Count(strings.ReplaceAll(v, "\\", ""), "=?")
		}
		if k := strings.ToLower(f.Key()); k == "content-type" || k == "content-disposition" {
			if _, params, err := mime.ParseMediaType(v); err == nil {
				p := 0
				for _, pv := range params {
					p += strings.Count(pv, "=?")
				}
				n = max(n, p)
			}
		}
		if w.wordsLeft -= n; w.wordsLeft < 0 {
			return false
		}
	}
	return true
}

// warn adds a warning unless the message already has it, up to maxWarnings.
func (w *walker) warn(text string) {
	switch {
	case slices.Contains(w.warnings, text):
	case len(w.warnings) < maxWarnings:
		w.warnings = append(w.warnings, text)
	default:
		w.suppressed = true
	}
}

// result returns the warnings, with warnSuppressed last when some were dropped.
func (w *walker) result() []string {
	if w.suppressed {
		return append(w.warnings, warnSuppressed)
	}
	return w.warnings
}

// legacy repairs 8-bit text that is not valid UTF-8 and declares no other
// charset (none, us-ascii or utf-8), and warns once per message for each of
// the two outcomes.
//
// The rule, in one pass: count the valid multi-byte UTF-8 sequences and the
// invalid sequences. An invalid sequence is a lead byte (0xC2..0xF4) with the
// continuation bytes (0x80..0xBF) that follow it, at most one fewer than the
// lead byte asks for (a cut character), or any other single invalid byte.
// A cut character at the very end of the text (a lead byte with whatever
// continuation bytes follow, reaching the end) does not count: that is a text
// truncated by byte length. When there is at least one valid multi-byte
// sequence and fewer invalid sequences than valid multi-byte sequences, the
// text is UTF-8 with a defect (cut inside a character, one stray byte): it is
// kept and only the invalid sequences become U+FFFD. Otherwise, a tie
// included, it is legacy 8-bit text and is decoded as Windows-1252, as mail
// clients do; real Latin-1 text almost never contains a valid multi-byte
// sequence. Bytes Windows-1252 leaves undefined
// become U+FFFD, so decoding never fails.
func (w *walker) legacy(s string) string {
	if looksLikeUTF8(s) {
		w.warn(warnInvalidUTF8)
		return strings.ToValidUTF8(s, "\uFFFD")
	}
	w.warn(warnLegacy8Bit)
	out, err := charmap.Windows1252.NewDecoder().String(s)
	if err != nil {
		return strings.ToValidUTF8(s, "\uFFFD")
	}
	return out
}

// looksLikeUTF8 applies the rule described at legacy.
func looksLikeUTF8(s string) bool {
	valid, invalid := 0, 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			for skip := cutContinuations(s[i]); skip > 0 && size < len(s)-i && isContinuation(s[i+size]); skip-- {
				size++
			}
			if i+size < len(s) || !isLead(s[i]) {
				invalid++ // a cut character at the very end does not count
			}
		case size > 1:
			valid++
		}
		i += size
	}
	return valid > 0 && invalid < valid
}

// cutContinuations is how many continuation bytes a cut character with this
// lead byte can still have: one fewer than the lead byte asks for.
func cutContinuations(b byte) int {
	switch {
	case 0xc2 <= b && b <= 0xdf:
		return 0
	case 0xe0 <= b && b <= 0xef:
		return 1
	case 0xf0 <= b && b <= 0xf4:
		return 2
	}
	return 0
}

func isContinuation(b byte) bool { return 0x80 <= b && b <= 0xbf }

func isLead(b byte) bool { return 0xc2 <= b && b <= 0xf4 }

// decodeText decodes RFC 2047 encoded words, as message.HeaderFields.Text
// does, in a value that may already have been rewritten by legacy.
func decodeText(s string) (string, error) {
	var h message.Header
	h.Set("X", s)
	return h.Text("X")
}

func (w *walker) walk(h message.Header, body io.Reader, depth int) error {
	if depth > maxDepth {
		return bridge.Invalid(textMalformed)
	}

	ctype, params := "text/plain", map[string]string(nil)
	if h.Get("Content-Type") != "" {
		var err error
		if ctype, params, err = h.ContentType(); err != nil {
			return bridge.Invalid(textMalformed)
		}
	}

	var disp string
	var dparams map[string]string
	if strings.TrimSpace(h.Get("Content-Disposition")) != "" {
		// Ignoring a malformed value could make an attachment the body.
		var err error
		if disp, dparams, err = h.ContentDisposition(); err != nil {
			return bridge.Invalid(textMalformed)
		}
	}

	// A multipart below the top level with Content-Disposition: attachment
	// is kept as one attachment, bytes as received; any other multipart is
	// walked into.
	if strings.HasPrefix(ctype, "multipart/") && (depth == 0 || disp != "attachment") {
		boundary := params["boundary"]
		if boundary == "" {
			return bridge.Invalid(textMalformed)
		}
		mr := textproto.NewMultipartReader(newFieldGuard(body, boundary, w.budget), boundary)
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return bridge.Invalid(textMalformed)
			}
			if w.parts++; w.parts > maxParts {
				return bridge.Invalid(textMalformed)
			}
			ph := message.Header{Header: part.Header}
			if !w.countWords(ph) {
				return bridge.Invalid(textMalformed)
			}
			if err := w.walk(ph, part, depth+1); err != nil {
				return err
			}
		}
	}

	filename := dparams["filename"]
	if filename == "" {
		filename = params["name"]
	}
	filename = bridge.StripControl(filename)
	contentID := strings.TrimSpace(h.Get("Content-ID"))
	contentID = strings.TrimSuffix(strings.TrimPrefix(contentID, "<"), ">")
	if contentID = bridge.StripControl(contentID); strings.TrimSpace(contentID) == "" {
		contentID = ""
	}

	isBody := false
	if disp != "attachment" && filename == "" {
		switch {
		case ctype == "text/plain" && w.msg.Text == nil:
			isBody = true
		case ctype == "text/html" && w.msg.HTML == nil:
			isBody = true
		}
	}

	// Bodies are decoded to UTF-8. For an attachment the Content-Type is
	// hidden from go-message, so only the transfer encoding is decoded.
	eh := h
	if !isBody {
		eh = h.Copy()
		eh.Set("Content-Type", "application/octet-stream")
	}
	e, err := message.New(eh, body)
	if err != nil { // unknown transfer encoding or, for a body, charset
		return bridge.Invalid(textMalformed)
	}
	data, err := io.ReadAll(e.Body)
	if err != nil {
		return bridge.Invalid(textMalformed)
	}

	if isBody && undeclaredCharset(params["charset"]) && !utf8.Valid(data) {
		data = []byte(w.legacy(string(data)))
	}

	switch {
	case isBody && ctype == "text/plain":
		s := string(data)
		w.msg.Text = &s
	case isBody:
		s := string(data)
		w.msg.HTML = &s
	default:
		if disp == "" && filename == "" && contentID == "" {
			w.warn(fmt.Sprintf("part of type %q treated as attachment without disposition", warnType(ctype)))
		}
		w.msg.Attachments = append(w.msg.Attachments, bridge.Attachment{
			Filename:    filename,
			ContentType: attachmentType(ctype, params),
			ContentID:   contentID,
			Data:        data,
		})
	}
	return nil
}

// undeclaredCharset reports whether a body's charset label lets go-message
// pass its bytes through unchanged: none, us-ascii or utf-8.
func undeclaredCharset(label string) bool {
	switch strings.ToLower(label) {
	case "", "us-ascii", "utf-8":
		return true
	}
	return false
}

// warnType makes a sender-controlled content type fit for a log line: no
// control characters, at most maxWarnType characters.
func warnType(ctype string) string {
	ctype = bridge.StripControl(ctype)
	n := 0
	for i := range ctype {
		if n == maxWarnType {
			return ctype[:i]
		}
		n++
	}
	return ctype
}

// attachmentType is the media type with its parameters, so the charset of a
// text attachment travels with its undecoded bytes. The name parameter is
// left out: it is the filename, which Attachment carries on its own.
func attachmentType(ctype string, params map[string]string) string {
	kept := make(map[string]string, len(params))
	for k, v := range params {
		if k != "name" {
			kept[k] = v
		}
	}
	if t := mime.FormatMediaType(ctype, kept); t != "" {
		return t
	}
	return ctype
}

// originalName returns the field name as written in the message; the header
// reader only offers the canonical form (X-Lm-Tag for X-LM-Tag).
func originalName(f message.HeaderFields) string {
	if raw, err := f.Raw(); err == nil {
		if name, _, found := bytes.Cut(raw, []byte(":")); found {
			if n := strings.TrimSpace(string(name)); n != "" {
				return n
			}
		}
	}
	return f.Key()
}
