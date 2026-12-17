package smtpd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
	"github.com/wetransform-os/smtp-bridge/internal/observability"
)

const (
	commandTimeout  = 5 * time.Minute
	defaultSlotWait = 5 * time.Second
	// maxLineLength bounds command and DATA lines. go-smtp's default of 2000
	// refuses real mail (unwrapped HTML, long unfolded headers); 0 would lift
	// the bound on command lines before AUTH as well.
	maxLineLength = 1 << 20
)

// Listener indexes.
const (
	lSubmission = iota
	lTLS
	lPlain
	numListeners
)

var listenerNames = [numListeners]string{"submission", "tls", "plain"}

// Server runs the SMTP listeners: submission with STARTTLS, implicit TLS and
// the plain test listener, each off when its address is empty.
type Server struct {
	cfg       *config.Config
	be        bridge.Backend
	log       *slog.Logger
	metrics   *observability.Metrics
	health    *observability.Health
	tracker   *Tracker
	certs     *CertSource // nil when no listener uses TLS
	tlsConfig *tls.Config
	maxBytes  int64
	maxRcpts  int

	slots    chan struct{} // message slots
	slotWait time.Duration // how long Data waits for a slot
	closing  chan struct{} // closed when Shutdown begins
	failed   chan error    // the first listener that stopped outside Shutdown

	dataReturnHook func() // tests only: runs as Data returns, before go-smtp writes the reply

	// inflight counts transactions that hold a slot or whose reply is not
	// written yet. Shutdown waits for it.
	inflight sync.WaitGroup
	serving  sync.WaitGroup

	mu        sync.Mutex
	started   bool
	shutting  bool
	listeners [numListeners]net.Listener
}

// New prepares a server; Start opens the listeners. The certificate pair is
// loaded here when the submission or the TLS listener is on.
func New(cfg *config.Config, be bridge.Backend, log *slog.Logger, m *observability.Metrics, h *observability.Health) (*Server, error) {
	s := &Server{
		cfg:      cfg,
		be:       be,
		log:      log,
		metrics:  m,
		health:   h,
		maxBytes: cfg.MaxMessageBytes,
		maxRcpts: cfg.MaxRecipients,
		slots:    make(chan struct{}, max(cfg.MaxConcurrentMessages, 1)),
		slotWait: defaultSlotWait,
		closing:  make(chan struct{}),
		failed:   make(chan error, 1),
	}
	limits := be.Limits()
	if s.maxBytes == 0 {
		s.maxBytes = limits.MaxMessageBytes
	}
	if s.maxRcpts == 0 {
		s.maxRcpts = limits.MaxRecipients
	}
	if cfg.ListenSubmission != "" || cfg.ListenTLS != "" {
		certs, err := NewCertSource(cfg.TLSCertFile, cfg.TLSKeyFile, log)
		if err != nil {
			return nil, err
		}
		s.certs = certs
		s.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.GetCertificate}
	}
	s.tracker = NewTracker(cfg.MaxSessions, cfg.AllowedCIDRs, m.SessionOpened, m.SessionClosed)
	return s, nil
}

// Start opens the configured listeners, serves them and sets health ready.
// If any listener cannot be bound, none stays open and the error is returned.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.shutting {
		return errors.New("smtp server already started")
	}
	addrs := [numListeners]string{s.cfg.ListenSubmission, s.cfg.ListenTLS, s.cfg.ListenPlain}
	var ls [numListeners]net.Listener
	for i, addr := range addrs {
		if addr == "" {
			continue
		}
		l, err := net.Listen("tcp", addr)
		if err != nil {
			for _, o := range ls {
				if o != nil {
					_ = o.Close()
				}
			}
			return fmt.Errorf("%s listener: %w", listenerNames[i], err)
		}
		ls[i] = l
	}
	s.listeners = ls
	s.started = true

	if l := ls[lSubmission]; l != nil {
		s.serve(lSubmission, s.newSMTPServer(s.tlsConfig, false), s.tracker.Wrap(l, true))
	}
	if l := ls[lTLS]; l != nil {
		// go-smtp recognises TLS only by the *tls.Conn type, so TLS sits
		// above the tracking listener.
		s.serve(lTLS, s.newSMTPServer(nil, false), tls.NewListener(s.tracker.Wrap(l, false), s.tlsConfig))
	}
	if l := ls[lPlain]; l != nil {
		s.log.Warn("plain SMTP listener is on, AUTH is allowed without TLS; use it for local tests only",
			"addr", l.Addr().String())
		s.serve(lPlain, s.newSMTPServer(nil, true), s.tracker.Wrap(l, true))
	}
	s.health.SetReady(true)
	return nil
}

func (s *Server) newSMTPServer(tlsConfig *tls.Config, insecureAuth bool) *smtp.Server {
	srv := smtp.NewServer(smtp.BackendFunc(s.newSession))
	srv.Domain = s.cfg.Hostname
	srv.MaxMessageBytes = s.maxBytes
	srv.MaxRecipients = s.maxRcpts
	srv.MaxLineLength = maxLineLength
	srv.ReadTimeout = commandTimeout
	srv.WriteTimeout = commandTimeout
	srv.EnableSMTPUTF8 = true
	srv.ErrorLog = errorLog{s.log}
	srv.TLSConfig = tlsConfig
	srv.AllowInsecureAuth = insecureAuth
	// Debug stays unset: it would dump the dialogue, AUTH included.
	return srv
}

func (s *Server) serve(i int, srv *smtp.Server, l net.Listener) {
	s.log.Info("SMTP listener started", "listener", listenerNames[i], "addr", l.Addr().String())
	s.serving.Add(1)
	go func() {
		defer s.serving.Done()
		err := srv.Serve(l)
		if s.shuttingDown() {
			return
		}
		s.log.Error("SMTP listener stopped", "listener", listenerNames[i], "error", err)
		s.health.SetReady(false)
		select {
		case s.failed <- fmt.Errorf("%s listener stopped: %w", listenerNames[i], err):
		default: // an earlier failure is already reported
		}
	}()
}

// Failed delivers an error when a listener stops while the server is not
// shutting down. The server is then not ready; the caller should shut it
// down and exit, so that the process is restarted.
func (s *Server) Failed() <-chan error { return s.failed }

// Addrs returns the bound listener addresses, nil for a listener that is off.
func (s *Server) Addrs() (submission, tlsAddr, plain net.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	addr := func(l net.Listener) net.Addr {
		if l == nil {
			return nil
		}
		return l.Addr()
	}
	return addr(s.listeners[lSubmission]), addr(s.listeners[lTLS]), addr(s.listeners[lPlain])
}

// ReloadCertificate re-reads the certificate pair (SIGHUP) and reports
// whether there was one to reload. On error the old pair stays in use; the
// caller logs the error. Without TLS listeners it does nothing and returns
// false.
func (s *Server) ReloadCertificate() (bool, error) {
	if s.certs == nil {
		return false, nil
	}
	return true, s.certs.Reload()
}

// Shutdown stops accepting connections and sets health not ready. From then
// on MAIL, RCPT and DATA get 421. Transactions that hold a message slot
// finish and get their reply; when none is left, or when ctx ends, every
// remaining connection is closed. It returns ctx's error if the grace period
// ran out.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if !s.shutting {
		s.shutting = true
		close(s.closing)
	}
	ls := s.listeners
	s.mu.Unlock()

	s.health.SetReady(false)
	for _, l := range ls {
		if l != nil {
			_ = l.Close()
		}
	}

	idle := make(chan struct{})
	go func() {
		s.inflight.Wait()
		close(idle)
	}()
	var err error
	select {
	case <-idle:
	case <-ctx.Done():
		err = ctx.Err()
	}
	s.tracker.CloseAll()
	s.serving.Wait()
	return err
}

func (s *Server) shuttingDown() bool {
	select {
	case <-s.closing:
		return true
	default:
		return false
	}
}

// acquire takes a message slot within slotWait and registers the transaction
// with the shutdown wait. It returns the refusal reply, or nil.
func (s *Server) acquire() *smtp.SMTPError {
	if s.shuttingDown() {
		return replyShutdown
	}
	t := time.NewTimer(s.slotWait)
	defer t.Stop()
	select {
	case s.slots <- struct{}{}:
	case <-t.C:
		return replyBusy
	case <-s.closing:
		return replyShutdown
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutting {
		<-s.slots
		return replyShutdown
	}
	// Under s.mu with shutting false, so no Add races Shutdown's Wait.
	s.inflight.Add(1)
	return nil
}

func (s *Server) releaseSlot() { <-s.slots }

// errorLog sends go-smtp's internal error log (handshake failures, panics)
// to the JSON logger instead of stderr.
type errorLog struct{ log *slog.Logger }

func (e errorLog) Printf(format string, v ...any) {
	e.log.Warn("smtp server error", "error", fmt.Sprintf(format, v...))
}

func (e errorLog) Println(v ...any) {
	e.log.Warn("smtp server error", "error", strings.TrimSuffix(fmt.Sprintln(v...), "\n"))
}
