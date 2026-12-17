package smtpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/mime"
	"github.com/wetransform-os/smtp-bridge/internal/observability"
)

// resultAborted is the transaction result of a transfer that ended without a
// reply from Data; the other results are sent, tempfail and permfail.
const resultAborted = "aborted"

// errDataPanic replaces a panic value from Data, which may quote message
// content, when the panic is passed on to go-smtp (which logs it).
var errDataPanic = errors.New("panic while handling a message (value not logged)")

// session is one SMTP session. go-smtp creates it on EHLO (again after
// STARTTLS) and calls its methods from the connection's goroutine, except
// Data for BDAT, which runs on a goroutine of its own and can overlap a
// Reset (RSET during a chunked transfer); mu guards the fields for that.
type session struct {
	srv      *Server
	clientIP string

	mu    sync.Mutex
	cred  bridge.Credential // nil until AUTH succeeded
	from  string
	rcpts []string
	// replyPending counts shutdown tokens of finished Data calls whose reply
	// go-smtp has not written yet; Reset releases all of them. A counter, not
	// a flag: go-smtp's BDAT race can let a Data finish after the Reset meant
	// for it, and a flag would then lose a token.
	replyPending int
}

var _ smtp.AuthSession = (*session)(nil)

func (s *Server) newSession(c *smtp.Conn) (smtp.Session, error) {
	ip := ""
	if a, ok := addrOf(c.Conn().RemoteAddr()); ok {
		ip = a.String()
	}
	return &session{srv: s, clientIP: ip}, nil
}

func (s *session) AuthMechanisms() []string { return []string{sasl.Plain, loginMech} }

func (s *session) Auth(mech string) (sasl.Server, error) {
	switch mech {
	case sasl.Plain:
		return sasl.NewPlainServer(func(identity, username, password string) error {
			if identity != "" && identity != username {
				// Acting for another identity is not supported.
				s.srv.log.Warn("authentication failed", "client_ip", s.clientIP)
				return replyAuthInvalid
			}
			return s.authenticate(username, password)
		}), nil
	case loginMech:
		return newLoginServer(s.authenticate), nil
	}
	return nil, smtp.ErrAuthUnknownMechanism
}

// authenticate delegates to the backend. A failure is logged with the client
// IP only, never the attempted username or password.
func (s *session) authenticate(username, password string) error {
	cred, err := s.srv.be.Authenticate(username, password)
	if err != nil {
		s.srv.log.Warn("authentication failed", "client_ip", s.clientIP)
		if errors.Is(err, bridge.ErrBadCredentials) {
			return replyAuthInvalid
		}
		return replyAuthTemp
	}
	s.mu.Lock()
	s.cred = cred
	s.mu.Unlock()
	return nil
}

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	if s.srv.shuttingDown() {
		return replyShutdown
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cred == nil {
		return replyAuthNeeded
	}
	s.from = from
	s.rcpts = nil
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	if s.srv.shuttingDown() {
		return replyShutdown
	}
	// An address with a control character, or one that is not valid UTF-8,
	// could reach the provider as another mailbox: formatting could drop the
	// character, JSON encoding replaces an invalid byte with U+FFFD.
	if strings.ContainsFunc(to, unicode.IsControl) || !utf8.ValidString(to) {
		return replyBadRcpt
	}
	s.mu.Lock()
	s.rcpts = append(s.rcpts, to)
	s.mu.Unlock()
	return nil
}

func (s *session) Reset() {
	s.mu.Lock()
	s.from = ""
	s.rcpts = nil
	pending := s.replyPending
	s.replyPending = 0
	s.mu.Unlock()
	for range pending {
		s.srv.inflight.Done()
	}
}

func (s *session) Logout() error {
	s.Reset()
	s.mu.Lock()
	s.cred = nil
	s.mu.Unlock()
	return nil
}

// Data receives the message within a message slot and sends it. Every
// outcome writes one transaction log line and one message metric.
func (s *session) Data(r io.Reader) error {
	start := time.Now()
	s.mu.Lock()
	cred, from, rcpts := s.cred, s.from, append([]string(nil), s.rcpts...)
	s.mu.Unlock()
	tx := observability.Transaction{
		Backend:      s.srv.be.Name(),
		ClientIP:     s.clientIP,
		SenderDomain: domainOf(from),
		Recipients:   len(rcpts),
	}
	if cred != nil {
		tx.CredentialFP = cred.Fingerprint()
	}

	if reply := s.srv.acquire(); reply != nil {
		reason := observability.ReasonBusy
		if reply == replyShutdown {
			reason = observability.ReasonShutdown
		}
		return s.finish(&tx, start, reply, reason)
	}
	// A panic (in the parser or the backend) is logged and counted as the
	// 421 go-smtp answers with, then passed on with a fixed value so the
	// library still closes the connection. The panic value is never logged:
	// it may quote message content. Registered first, so it runs after the
	// slot and token are released below.
	defer func() {
		if p := recover(); p != nil {
			s.srv.log.Error("panic while handling a message", "client_ip", s.clientIP)
			_ = s.finish(&tx, start, replyPanic, observability.ReasonPanic)
			panic(errDataPanic)
		}
	}()
	// go-smtp writes the reply after Data returns. The shutdown token is kept
	// until then (released by Reset, which go-smtp calls after the reply), so
	// Shutdown cannot close the connection before the reply is out. The
	// exception is a BDAT transfer aborted by RSET or a closed connection:
	// no reply follows, so the token goes at once.
	replyFollows := true
	defer func() {
		s.srv.releaseSlot()
		if replyFollows {
			s.holdForReply()
		} else {
			s.srv.inflight.Done()
		}
		if s.srv.dataReturnHook != nil {
			s.srv.dataReturnHook()
		}
	}()

	raw, err := io.ReadAll(r)
	tx.SizeBytes = int64(len(raw))
	if err != nil {
		// Nothing is sent. The library's own errors (552 for an oversized
		// message) are its replies, returned unchanged.
		if errors.Is(err, smtp.ErrDataReset) {
			// A BDAT transfer ended by RSET, a closed connection or go-smtp's
			// own BDAT size check (which has already answered 552). Data
			// cannot tell these apart and no reply of its own follows.
			replyFollows = false
			return s.finishAborted(&tx, start, err)
		}
		if errors.Is(err, smtp.ErrTooLongLine) {
			// Permanent: the same message would fail again. go-smtp then
			// closes the connection at the next command, as the line limit
			// stays exceeded.
			return s.finish(&tx, start, replyLineTooLong, observability.ReasonLineTooLong)
		}
		if errors.Is(err, smtp.ErrDataTooLarge) {
			return s.finish(&tx, start, smtp.ErrDataTooLarge, observability.ReasonTooLarge)
		}
		var se *smtp.SMTPError
		if errors.As(err, &se) {
			return s.finish(&tx, start, se, "")
		}
		return s.finish(&tx, start, replyReadFailed, observability.ReasonReadFailed)
	}

	msg, warnings, err := mime.ParseWithWarnings(from, rcpts, raw)
	for _, w := range warnings {
		s.srv.log.Info("message warning", "client_ip", s.clientIP, "detail", w)
	}
	if err != nil {
		return s.finish(&tx, start, replyFor(err), observability.ReasonMalformed)
	}

	// Not cancelled by shutdown: a send that started finishes.
	sendStart := time.Now()
	res, err := s.srv.be.Send(context.Background(), cred, msg)
	elapsed := time.Since(sendStart)
	if err != nil {
		status, counted := 0, true
		reason := bridge.ClassUnavailable.String() // what replyFor makes of an unclassified error
		var be *bridge.Error
		if errors.As(err, &be) {
			status = be.Status // 0 when no response arrived
			// Refused by the backend before any request was made.
			counted = be.Class != bridge.ClassInvalidMessage || be.Status != 0
			// Code and reason only: Text may quote provider messages.
			tx.ProviderCode, tx.ProviderReason = be.Code, be.Reason
			tx.ProviderFields, tx.RetryAfter = be.Fields, be.RetryAfter
			if _, known := classReplies[be.Class]; known {
				reason = be.Class.String()
			}
			switch {
			case be.Cause == nil:
			case be.Status == 0:
				s.srv.log.Warn("provider unreachable", "backend", tx.Backend,
					"credential_fp", tx.CredentialFP, "client_ip", tx.ClientIP, "cause", be.Cause.Error())
			default: // an error status whose body could not be read
				s.srv.log.Warn("provider response unreadable", "backend", tx.Backend,
					"credential_fp", tx.CredentialFP, "client_ip", tx.ClientIP,
					"provider_status", be.Status, "cause", be.Cause.Error())
			}
		}
		tx.ProviderStatus = status
		if counted {
			s.srv.metrics.BackendRequest(tx.Backend, status, elapsed)
		}
		return s.finish(&tx, start, replyFor(err), reason)
	}

	s.srv.metrics.BackendRequest(tx.Backend, res.Status, elapsed)
	tx.ProviderStatus = res.Status
	tx.MessageID = res.MessageID
	text := "Message accepted for delivery"
	if id := sanitizeReplyText(res.MessageID); id != "" {
		text += " id=" + id
	} else {
		s.srv.log.Warn("provider accepted the message without a readable id",
			"backend", tx.Backend, "credential_fp", tx.CredentialFP,
			"client_ip", tx.ClientIP, "provider_status", res.Status)
	}
	return s.finish(&tx, start, &smtp.SMTPError{Code: 250, EnhancedCode: smtp.EnhancedCode{2, 0, 0}, Message: text}, "")
}

// finishAborted logs and counts a transfer that ended without a reply from
// Data, as result "aborted" with no SMTP code.
func (s *session) finishAborted(tx *observability.Transaction, start time.Time, err error) error {
	tx.Result = resultAborted
	tx.Duration = time.Since(start)
	observability.LogTransaction(s.srv.log, *tx)
	s.srv.metrics.Message(tx.Result, tx.SizeBytes)
	return err
}

// finish logs the transaction with its reason (see observability.Transaction),
// counts it and returns its reply.
func (s *session) finish(tx *observability.Transaction, start time.Time, reply *smtp.SMTPError, reason string) error {
	tx.SMTPCode = reply.Code
	tx.Reason = reason
	if ec := reply.EnhancedCode; ec[0] > 0 {
		tx.EnhancedCode = fmt.Sprintf("%d.%d.%d", ec[0], ec[1], ec[2])
	}
	switch reply.Code / 100 {
	case 2:
		tx.Result = "sent"
	case 4:
		tx.Result = "tempfail"
	default:
		tx.Result = "permfail"
	}
	tx.Duration = time.Since(start)
	observability.LogTransaction(s.srv.log, *tx)
	s.srv.metrics.Message(tx.Result, tx.SizeBytes)
	return reply
}

func (s *session) holdForReply() {
	s.mu.Lock()
	s.replyPending++
	s.mu.Unlock()
}

// domainOf returns the domain of an envelope address, lower-cased, or "".
func domainOf(addr string) string {
	if i := strings.LastIndexByte(addr, '@'); i >= 0 {
		return strings.ToLower(addr[i+1:])
	}
	return ""
}
