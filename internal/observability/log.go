// Package observability provides logging, metrics and health endpoints.
package observability

import (
	"context"
	"io"
	"log/slog"
	"time"
)

// NewLogger returns a JSON logger writing to w at the given level.
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
}

// Transaction is the one log record per mail transaction. It deliberately has
// no field for subjects, bodies, full addresses or SMTP reply texts.
type Transaction struct {
	Backend, CredentialFP, ClientIP, SenderDomain string
	Recipients                                    int
	SizeBytes                                     int64
	Result                                        string // "sent" | "tempfail" | "permfail" | "aborted"
	SMTPCode                                      int
	EnhancedCode                                  string // e.g. "4.3.1", "" when there is no reply
	Reason                                        string // why it failed, see below; "" for sent and aborted
	ProviderStatus                                int
	ProviderCode, ProviderReason                  string
	ProviderFields                                []string
	RetryAfter, MessageID                         string
	Duration                                      time.Duration
}

// Reason is the backend's error class name (bridge.Class.String()) when the
// backend refused the send, or one of these core reasons. Another reply of
// the SMTP library has no reason.
const (
	ReasonBusy        = "busy"          // no free message slot
	ReasonReadFailed  = "read_failed"   // the message data could not be read
	ReasonLineTooLong = "line_too_long" // a DATA line over the line length limit
	ReasonTooLarge    = "too_large"     // over the size limit (the library's 552)
	ReasonMalformed   = "malformed"     // the MIME parser refused the message
	ReasonShutdown    = "shutdown"      // DATA after shutdown began
	ReasonPanic       = "panic"         // panic while handling the message
)

// LogTransaction writes one "transaction" line: info for sent, warn otherwise.
func LogTransaction(l *slog.Logger, t Transaction) {
	level := slog.LevelWarn
	if t.Result == "sent" {
		level = slog.LevelInfo
	}
	l.LogAttrs(context.Background(), level, "transaction",
		slog.String("backend", t.Backend),
		slog.String("credential_fp", t.CredentialFP),
		slog.String("client_ip", t.ClientIP),
		slog.String("sender_domain", t.SenderDomain),
		slog.Int("recipients", t.Recipients),
		slog.Int64("size_bytes", t.SizeBytes),
		slog.String("result", t.Result),
		slog.Int("smtp_code", t.SMTPCode),
		slog.String("enhanced_code", t.EnhancedCode),
		slog.String("reason", t.Reason),
		slog.Int("provider_status", t.ProviderStatus),
		slog.String("provider_code", t.ProviderCode),
		slog.String("provider_reason", t.ProviderReason),
		slog.Any("provider_fields", t.ProviderFields),
		slog.String("retry_after", t.RetryAfter),
		slog.String("message_id", t.MessageID),
		slog.Int64("duration_ms", t.Duration.Milliseconds()),
	)
}
