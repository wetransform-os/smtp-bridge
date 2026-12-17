package lettermint

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	lm "github.com/lettermint/lettermint-go/v3"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
)

const (
	textRejected    = "Lettermint rejected the token"
	textTooLarge    = "Message too large for Lettermint"
	textInProgress  = "Duplicate in progress, retry later"
	textRefused     = "Duplicate refused, an earlier attempt may have been sent: "
	textRateLimited = "Rate limited, retry later"
	textUnavailable = "Lettermint temporarily unavailable"
	textUnreachable = "Upstream unreachable"
	textInvalid     = "Message refused as invalid by Lettermint" // a 422 without a message

	reasonConcurrent = "concurrent_idempotent_requests"

	// maxLogValue caps provider-supplied values that are logged.
	maxLogValue = 200
	// maxLogFields caps the number of failing field names that are logged.
	maxLogFields = 20
)

// statusHolder receives the HTTP status of the response to one call.
type statusHolder struct{ status atomic.Int32 }

type holderKey struct{}

// recordingTransport stores the response status in the holder found in the
// request context and limits the response body.
type recordingTransport struct{ next http.RoundTripper }

func (t *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	if h, ok := r.Context().Value(holderKey{}).(*statusHolder); ok {
		h.status.Store(int32(resp.StatusCode)) //nolint:gosec // HTTP status fits
	}
	resp.Body = limitBody(resp.Body)
	return resp, nil
}

// Send makes one API call. A failure is returned as *bridge.Error.
func (b *Backend) Send(ctx context.Context, cred bridge.Credential, msg *bridge.Message) (bridge.Result, error) {
	c, ok := cred.(credential)
	if !ok {
		return bridge.Result{}, &bridge.Error{Class: bridge.ClassUnavailable, Text: textUnavailable}
	}
	req, key, err := buildRequest(b.cfg, msg)
	if err != nil {
		return bridge.Result{}, err
	}
	client, err := lm.New(
		lm.WithSendingToken(c.token),
		lm.WithBaseURL(b.cfg.APIURL),
		lm.WithTimeout(b.cfg.APITimeout),
		lm.WithHTTPClient(b.httpClient),
	)
	if err != nil {
		return bridge.Result{}, &bridge.Error{Class: bridge.ClassUnavailable, Text: textUnavailable}
	}
	var opts []lm.IdempotentOption
	if key != "" {
		opts = append(opts, lm.WithIdempotencyKey(key))
	}
	holder := &statusHolder{}
	resp, err := client.Emails.Send(context.WithValue(ctx, holderKey{}, holder), req, opts...)
	status := int(holder.status.Load())
	if err == nil {
		return bridge.Result{MessageID: logValue(resp.MessageID, c.token), Status: status}, nil
	}
	// The provider answered 2xx: it has accepted the message, whatever the
	// SDK made of the body.
	if status >= 200 && status < 300 {
		var cve *lm.ClientValidationError
		if !errors.As(err, &cve) {
			return bridge.Result{Status: status}, nil
		}
	}
	be := classify(err)
	// An error status whose body could not be read (cut off, timed out):
	// the SDK reports a transport error, but the status is known. 409 needs
	// its body to tell its class, so it keeps the temporary reply.
	if (be.Class == bridge.ClassUnreachable || be.Class == bridge.ClassUnavailable) &&
		be.Status == 0 && status != 0 && (status < 200 || status >= 300) {
		cause := be.Cause
		if status != http.StatusConflict {
			be = fromStatus(apiFailure{status: status})
		}
		be.Status, be.Cause = status, cause
	}
	// The reply text must never carry the credential, even if the provider echoes it.
	be.Text = strings.ReplaceAll(be.Text, c.token, "[token]")
	be.Code, be.Reason = logValue(be.Code, c.token), logValue(be.Reason, c.token)
	if len(be.Fields) > maxLogFields { // sorted by fromStatus
		be.Fields = be.Fields[:maxLogFields]
	}
	for i, f := range be.Fields {
		be.Fields[i] = logValue(f, c.token)
	}
	if be.Cause != nil {
		// Logged by the core: keep the credential out of it as well, and cap
		// it, since a transport error may quote bytes the provider sent.
		be.Cause = errors.New(logValue(be.Cause.Error(), c.token))
	}
	return bridge.Result{}, be
}

// logValue makes a provider-supplied value safe to log and to quote in a
// reply: the credential replaced by [token], cut to maxLogValue characters.
func logValue(s, token string) string {
	s = strings.ReplaceAll(s, token, "[token]")
	n := 0
	for i := range s {
		if n == maxLogValue {
			return s[:i]
		}
		n++
	}
	return s
}

// apiFailure is what the error table needs from an SDK error.
type apiFailure struct {
	status  int
	code    string
	message string
	details any
	fields  map[string][]string
	retry   *string
}

// classify maps an SDK error to a *bridge.Error. Only the API message, the
// first field message and a client validation message reach the text.
func classify(err error) *bridge.Error {
	var (
		cve  *lm.ClientValidationError
		auth *lm.AuthenticationError
		perm *lm.PermissionError
		conf *lm.ConflictError
		val  *lm.ValidationError
		rate *lm.RateLimitError
		srv  *lm.ServerError
		api  *lm.APIError
		red  *lm.RedirectError
		unex *lm.UnexpectedResponseError
	)
	switch {
	case errors.As(err, &cve):
		return bridge.Invalid(cve.Message)
	case errors.As(err, &auth):
		return fromStatus(failure(&auth.APIError))
	case errors.As(err, &perm):
		return fromStatus(failure(&perm.APIError))
	case errors.As(err, &conf):
		return fromStatus(failure(&conf.APIError))
	case errors.As(err, &val):
		f := failure(&val.APIError)
		f.fields = val.Errors
		return fromStatus(f)
	case errors.As(err, &rate):
		f := failure(&rate.APIError)
		if rate.RetryAfter != nil {
			s := strconv.FormatInt(int64(rate.RetryAfter.Seconds()), 10)
			f.retry = &s
		}
		return fromStatus(f)
	case errors.As(err, &srv):
		return fromStatus(failure(&srv.APIError))
	case errors.As(err, &api):
		return fromStatus(failure(api))
	case errors.As(err, &red):
		return &bridge.Error{Class: bridge.ClassUnavailable, Text: textUnavailable, Status: red.Status}
	case errors.As(err, &unex):
		if unex.Status >= 200 && unex.Status < 300 {
			return unavailable(unex.Status)
		}
		return fromStatus(apiFailure{status: unex.Status, message: http.StatusText(unex.Status)})
	}
	var timeout *lm.TimeoutError
	var conn *lm.ConnectionError
	if errors.As(err, &timeout) || errors.As(err, &conn) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &bridge.Error{Class: bridge.ClassUnreachable, Text: textUnreachable, Cause: err}
	}
	return &bridge.Error{Class: bridge.ClassUnavailable, Text: textUnavailable}
}

func failure(a *lm.APIError) apiFailure {
	return apiFailure{status: a.Status, code: a.Code, message: a.Message, details: a.Details}
}

func unavailable(status int) *bridge.Error {
	return &bridge.Error{Class: bridge.ClassUnavailable, Text: textUnavailable, Status: status}
}

// fromStatus applies the "API status to error class" table.
func fromStatus(f apiFailure) *bridge.Error {
	e := &bridge.Error{Status: f.status, Code: f.code}
	switch f.status {
	case http.StatusUnauthorized:
		e.Class, e.Text = bridge.ClassAuthRejected, textRejected
	case http.StatusForbidden:
		e.Class, e.Text = bridge.ClassNotPermitted, "Not permitted"
		if f.message != "" {
			e.Text += ": " + f.message
		}
	case http.StatusConflict:
		if d, ok := f.details.(map[string]any); ok {
			e.Reason, _ = d["reason"].(string)
		}
		if e.Reason == reasonConcurrent {
			e.Class, e.Text = bridge.ClassDuplicateInProgress, textInProgress
		} else {
			e.Class, e.Text = bridge.ClassDuplicateRefused, textRefused+f.message
		}
	case http.StatusRequestEntityTooLarge:
		e.Class, e.Text = bridge.ClassTooLarge, textTooLarge
	case http.StatusUnprocessableEntity:
		e.Class, e.Text = bridge.ClassInvalidMessage, f.message
		if e.Text == "" {
			e.Text = textInvalid
		}
		if len(f.fields) > 0 {
			e.Fields = make([]string, 0, len(f.fields))
			for k := range f.fields {
				e.Fields = append(e.Fields, k)
			}
			slices.Sort(e.Fields)
			if msgs := f.fields[e.Fields[0]]; len(msgs) > 0 {
				e.Text += ": " + msgs[0]
			}
		}
	case http.StatusTooManyRequests:
		e.Class, e.Text = bridge.ClassRateLimited, textRateLimited
		if f.retry != nil {
			e.RetryAfter = *f.retry
		}
	default:
		e.Class, e.Text = bridge.ClassUnavailable, textUnavailable
	}
	return e
}
