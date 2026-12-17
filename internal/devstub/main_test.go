package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandler(t *testing.T) {
	var logs bytes.Buffer
	srv := httptest.NewServer(handler(log.New(&logs, "", 0)))
	defer srv.Close()

	for i, want := range []string{`{"message_id":"dev-1","status":"pending"}`, `{"message_id":"dev-2","status":"pending"}`} {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/send",
			strings.NewReader(`{"to":["a@example.com"],"cc":["b@example.com"],"text":"secret body"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-lettermint-token", "lm_secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted || string(b) != want {
			t.Errorf("request %d: got %d %s, want 202 %s", i+1, resp.StatusCode, b, want)
		}
	}
	out := logs.String()
	if !strings.Contains(out, "2 recipients") || strings.Count(out, "\n") != 2 {
		t.Errorf("log = %q, want one line per request with the recipient count", out)
	}
	if strings.Contains(out, "lm_secret") || strings.Contains(out, "secret body") {
		t.Errorf("log leaks token or content: %q", out)
	}
}
