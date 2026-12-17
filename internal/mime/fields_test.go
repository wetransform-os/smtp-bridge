package mime

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

// A multipart body with boundary "outer": a delimiter line, a delimiter with
// trailing whitespace, a close delimiter, near-miss lines, and a nested
// multipart whose boundary "out" is a prefix of the outer one. Only the three
// fields of the two outer part headers count.
const guardBody = "preamble\r\n" +
	"--outer\r\n" +
	"Content-Type: multipart/mixed; boundary=out\r\n" + // 1
	"X-A: 1\r\n" + // 2
	" folded\r\n" +
	"\r\n" +
	"--out\r\n" +
	"X-Inner: not counted by the outer guard\r\n" +
	"\r\n" +
	"inner body\r\n" +
	"--out--\r\n" +
	"--outerx\r\n" +
	"Y: near miss, body\r\n" +
	"--outer \t\r\n" +
	"Content-Type: text/plain\r\n" + // 3
	"\r\n" +
	"body: not a field\r\n" +
	"--outer--\r\n" +
	"epilogue: not a field\r\n"

const guardHeader = "From: a@example.org\r\nX: 1\r\n folded\r\n\r\nbody: not a field\r\n--x\r\nY: 2\r\n"

// guardHeaders are the header bytes of guardBody and guardHeader: every line
// of a header, its continuation lines, line endings and the empty line that
// ends it included.
const (
	guardBodyHeaders = "Content-Type: multipart/mixed; boundary=out\r\nX-A: 1\r\n folded\r\n\r\n" +
		"Content-Type: text/plain\r\n\r\n"
	guardHeaderHeader = "From: a@example.org\r\nX: 1\r\n folded\r\n\r\n"
	guardCut          = "From: a@example.org\r\nX: 1\r\n folded" // ends without a line ending
)

func TestFieldGuardSplitReads(t *testing.T) {
	readers := map[string]func(io.Reader) io.Reader{
		"plain":    func(r io.Reader) io.Reader { return r },
		"one byte": iotest.OneByteReader,
		"half":     iotest.HalfReader,
	}
	guards := []struct {
		name   string
		input  string
		make   func(io.Reader, *headerBudget) *fieldGuard
		fields int
		bytes  int
	}{
		{"multipart", guardBody, func(r io.Reader, b *headerBudget) *fieldGuard { return newFieldGuard(r, "outer", b) }, 3, len(guardBodyHeaders)},
		{"top-level header", guardHeader, newHeaderGuard, 2, len(guardHeaderHeader)},
		{"header cut at the end", guardCut, newHeaderGuard, 2, len(guardCut)},
	}
	for _, g := range guards {
		for name, wrap := range readers {
			budget := headerBudget{fields: 1000, bytes: 1000}
			out, err := io.ReadAll(g.make(wrap(bytes.NewReader([]byte(g.input))), &budget))
			if err != nil {
				t.Fatalf("%s, %s: %v", g.name, name, err)
			}
			if string(out) != g.input {
				t.Errorf("%s, %s: bytes changed", g.name, name)
			}
			if got := 1000 - budget.fields; got != g.fields {
				t.Errorf("%s, %s: counted %d fields, want %d", g.name, name, got, g.fields)
			}
			if got := 1000 - budget.bytes; got != g.bytes {
				t.Errorf("%s, %s: counted %d header bytes, want %d", g.name, name, got, g.bytes)
			}
		}
	}
}

// The byte budget fails the read once a header byte goes over it, and
// stays failed.
func TestFieldGuardByteBudget(t *testing.T) {
	n := len(guardHeaderHeader)
	for _, size := range []int{n, n - 1} {
		budget := headerBudget{fields: 1000, bytes: size}
		_, err := io.ReadAll(newHeaderGuard(iotest.OneByteReader(bytes.NewReader([]byte(guardHeader))), &budget))
		if size == n && err != nil {
			t.Errorf("budget %d: %v", size, err)
		}
		if size < n && !errors.Is(err, errHeaderTooLarge) {
			t.Errorf("budget %d: got %v, want %v", size, err, errHeaderTooLarge)
		}
	}
}

func TestFieldGuardReaderContract(t *testing.T) {
	for _, wrap := range []func(io.Reader) io.Reader{
		func(r io.Reader) io.Reader { return r }, iotest.OneByteReader, iotest.HalfReader,
	} {
		budget := headerBudget{fields: 1000, bytes: 1000}
		if err := iotest.TestReader(newFieldGuard(wrap(bytes.NewReader([]byte(guardBody))), "outer", &budget), []byte(guardBody)); err != nil {
			t.Error(err)
		}
		budget = headerBudget{fields: 1000, bytes: 1000}
		if err := iotest.TestReader(newHeaderGuard(wrap(bytes.NewReader([]byte(guardHeader))), &budget), []byte(guardHeader)); err != nil {
			t.Error(err)
		}
	}
}
