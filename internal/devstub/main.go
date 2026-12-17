// Command devstub is a stand-in for the provider API, for local development
// of the bridge. It accepts every send and prints one line per request.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync/atomic"
	"time"
)

const addr = ":8025"

func main() {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler(log.Default()),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("dev stub listening on %s", addr)
	log.Fatal(srv.ListenAndServe())
}

// handler answers POST /v1/send with 202 and a numbered message id. It logs
// the recipient count and body size, never the token or the content.
func handler(l *log.Logger) http.Handler {
	var n atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/send", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		var req struct {
			To  []string `json:"to"`
			CC  []string `json:"cc"`
			BCC []string `json:"bcc"`
		}
		_ = json.Unmarshal(body, &req) // counts only; an unparsable body counts as 0
		id := n.Add(1)
		l.Printf("send dev-%d: %d recipients, %d bytes", id, len(req.To)+len(req.CC)+len(req.BCC), len(body))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprintf(w, `{"message_id":"dev-%d","status":"pending"}`, id)
	})
	return mux
}
