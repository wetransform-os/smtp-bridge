package mime

import (
	"bytes"
	"errors"
	"io"
)

// maxHeaderFields bounds the header fields of a whole message: the top-level
// header and the header of every MIME entity. The header reader of go-message
// allocates for every field and has no bound of its own, and a field takes as
// little as four bytes, so the count is enforced on the stream, before the
// reader sees the fields.
const maxHeaderFields = 10000

// maxHeaderBytes bounds the header bytes of a whole message, counted like the
// fields: every line of every header, continuation lines, line endings and the
// empty line that ends a header included. The header reader keeps a field
// whole however long it is, and everything derived from headers (addresses,
// tags, forwarded headers) is bounded by this budget.
const maxHeaderBytes = 1 << 20

// maxEncodedWords bounds the RFC 2047 encoded words of a message, counted as
// occurrences of "=?" in the field values of the top-level header and of every
// entity header the walker visits, before anything is decoded. Decoding a word
// in a charset other than UTF-8, ISO-8859-1 or US-ASCII allocates about 40 KiB,
// and a word takes as little as ten bytes.
const maxEncodedWords = 1000

var (
	errTooManyFields  = errors.New("too many header fields")
	errHeaderTooLarge = errors.New("header too large")
)

// headerBudget is what is left of the header limits of one message.
type headerBudget struct{ fields, bytes int }

func newHeaderBudget() *headerBudget {
	return &headerBudget{fields: maxHeaderFields, bytes: maxHeaderBytes}
}

// fieldGuard passes a stream on and counts the header fields and header bytes
// in it against a budget shared by the whole message. Read fails once the budget is used up;
// with read-ahead that may come a little before the reader reaches the field,
// which is fine since it is fatal.
//
// For the top-level header (delim nil) the stream starts in a header, and the
// guard stops looking at the first empty line. For a multipart body (delim
// "--" + boundary) a header starts after each delimiter line and ends at the
// next empty line. The delimiter test is a superset of the multipart reader's
// (prefix, optional "--", then only space, tab or CR), and a header line cut
// off by the end of the stream is counted too, so a field the reader parses is
// never missed; a line wrongly taken for a delimiter only counts more. Every
// byte read while in a header counts, so the byte count is never below what
// the reader takes as header.
type fieldGuard struct {
	r        io.Reader
	delim    []byte
	budget   *headerBudget
	inHeader bool
	done     bool // the top-level header has ended: nothing more to count
	err      error

	// The current line: its length, first byte and up to len(delim)+2 bytes;
	// tailBad when a byte after those is not space, tab or CR; skip when the
	// rest of the line cannot change its classification.
	n       int
	first   byte
	head    []byte
	tailBad bool
	skip    bool
}

func newFieldGuard(r io.Reader, boundary string, budget *headerBudget) *fieldGuard {
	return &fieldGuard{r: r, delim: []byte("--" + boundary), budget: budget}
}

func newHeaderGuard(r io.Reader, budget *headerBudget) *fieldGuard {
	return &fieldGuard{r: r, budget: budget, inHeader: true}
}

func (g *fieldGuard) Read(p []byte) (int, error) {
	if g.err != nil {
		return 0, g.err
	}
	n, err := g.r.Read(p)
	if !g.done {
		g.scan(p[:n])
		if err != nil && g.inHeader {
			// The header reader returns a last line without a line ending
			// as a field: count it at the end of the stream.
			g.countField()
			g.n = 0
		}
		if g.err != nil {
			return 0, g.err
		}
	}
	return n, err
}

func (g *fieldGuard) scan(p []byte) {
	for i := 0; i < len(p) && !g.done && g.err == nil; {
		if g.skip {
			j := bytes.IndexByte(p[i:], '\n')
			if j < 0 {
				j = len(p) - i
			}
			if g.inHeader {
				g.countBytes(j)
			}
			if i += j; i == len(p) {
				return
			}
		}
		if g.inHeader {
			g.countBytes(1)
		}
		c := p[i]
		i++
		if c == '\n' {
			g.endLine()
			continue
		}
		if g.n == 0 {
			g.first = c
		}
		g.n++
		switch {
		case g.inHeader:
			// Only the first byte and whether the line is "" or "\r" matter.
			g.skip = g.n >= 2
		case len(g.head) < len(g.delim)+2:
			g.head = append(g.head, c)
			if len(g.head) <= len(g.delim) && g.head[len(g.head)-1] != g.delim[len(g.head)-1] {
				g.skip = true // not a delimiter line
			}
		case c != ' ' && c != '\t' && c != '\r':
			g.tailBad, g.skip = true, true
		}
	}
}

func (g *fieldGuard) endLine() {
	if g.inHeader {
		if g.n == 0 || (g.n == 1 && g.first == '\r') {
			g.inHeader = false
			g.done = g.delim == nil
		} else {
			g.countField()
		}
	} else if open, ok := g.delimiter(); ok {
		g.inHeader = open
	}
	g.n, g.head, g.tailBad, g.skip = 0, g.head[:0], false, false
}

// countField counts the current header line unless it is empty or a
// continuation line.
func (g *fieldGuard) countField() {
	if g.n == 0 || (g.n == 1 && g.first == '\r') || g.first == ' ' || g.first == '\t' {
		return
	}
	if g.budget.fields--; g.budget.fields < 0 {
		g.err = errTooManyFields
	}
}

// countBytes counts n header bytes.
func (g *fieldGuard) countBytes(n int) {
	if g.budget.bytes -= n; g.budget.bytes < 0 && g.err == nil {
		g.err = errHeaderTooLarge
	}
}

// delimiter reports whether the current line is a delimiter line, and
// whether it opens a part (false for the close delimiter).
func (g *fieldGuard) delimiter() (open, ok bool) {
	if g.tailBad || len(g.head) < len(g.delim) || !bytes.HasPrefix(g.head, g.delim) {
		return false, false
	}
	rest := g.head[len(g.delim):]
	closing := bytes.HasPrefix(rest, []byte("--"))
	if closing {
		rest = rest[2:]
	}
	for _, c := range rest {
		if c != ' ' && c != '\t' && c != '\r' {
			return false, false
		}
	}
	return !closing, true
}
