package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// recorded is one request the stub received.
type recorded struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// payload is the part of the Lettermint send request the tests look at.
type payload struct {
	From        string   `json:"from"`
	To          []string `json:"to"`
	CC          []string `json:"cc"`
	BCC         []string `json:"bcc"`
	Subject     string   `json:"subject"`
	Text        string   `json:"text"`
	HTML        string   `json:"html"`
	Attachments []struct {
		Filename    string `json:"filename"`
		Content     string `json:"content"`
		ContentType string `json:"content_type"`
		ContentID   string `json:"content_id"`
	} `json:"attachments"`
}

func (r recorded) payload(t *testing.T) payload {
	t.Helper()
	var p payload
	if err := json.Unmarshal(r.Body, &p); err != nil {
		t.Fatalf("stub request body is not JSON: %v", err)
	}
	return p
}

// reply is what the stub answers.
type reply struct {
	status  int
	body    string
	headers map[string]string
}

func accepted(id string) reply {
	return reply{status: http.StatusAccepted, body: fmt.Sprintf(`{"message_id":%q,"status":"pending"}`, id)}
}

// stub is a stand-in for the Lettermint API. It records every request and
// answers from script, which gets the 1-based call number and the request.
// The default script accepts every message; the same Idempotency-Key gets
// the same message id, as the real API does.
type stub struct {
	*httptest.Server

	mu     sync.Mutex
	reqs   []recorded
	script func(n int, r recorded) reply
	ids    map[string]string // idempotency key -> message id
}

func newStub(t *testing.T, tls bool, script func(n int, r recorded) reply) *stub {
	t.Helper()
	s := &stub{script: script, ids: map[string]string{}}
	h := http.HandlerFunc(s.handle)
	if tls {
		s.Server = httptest.NewTLSServer(h)
	} else {
		s.Server = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

func (s *stub) handle(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	rec := recorded{Method: req.Method, Path: req.URL.Path, Header: req.Header.Clone(), Body: body}

	s.mu.Lock()
	s.reqs = append(s.reqs, rec)
	n := len(s.reqs)
	script := s.script
	var r reply
	if script == nil {
		key := req.Header.Get("Idempotency-Key")
		id, ok := s.ids[key]
		if !ok {
			id = fmt.Sprintf("msg-%d", n)
			if key != "" {
				s.ids[key] = id
			}
		}
		r = accepted(id)
	}
	s.mu.Unlock()
	if script != nil {
		r = script(n, rec)
	}

	for k, v := range r.headers {
		w.Header().Set(k, v)
	}
	w.WriteHeader(r.status)
	_, _ = io.WriteString(w, r.body)
}

// requests returns a copy of what the stub has received so far.
func (s *stub) requests() []recorded {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recorded(nil), s.reqs...)
}

// apiURL is the base URL to give the bridge.
func (s *stub) apiURL() string { return s.URL + "/v1" }

// bySubject answers according to the subject of the request; an unknown
// subject gets a 500.
func bySubject(t *testing.T, replies map[string]reply) func(int, recorded) reply {
	return func(_ int, r recorded) reply {
		var p payload
		if err := json.Unmarshal(r.Body, &p); err != nil {
			t.Errorf("stub request body is not JSON: %v", err)
			return reply{status: http.StatusInternalServerError, body: `{}`}
		}
		if rep, ok := replies[p.Subject]; ok {
			return rep
		}
		t.Errorf("stub got an unexpected subject %q", p.Subject)
		return reply{status: http.StatusInternalServerError, body: `{}`}
	}
}
