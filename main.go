// Command smtp-bridge is an SMTP submission server that forwards mail through a provider's HTTPS API.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/wetransform-os/smtp-bridge/internal/backend"
	"github.com/wetransform-os/smtp-bridge/internal/config"
	"github.com/wetransform-os/smtp-bridge/internal/observability"
	"github.com/wetransform-os/smtp-bridge/internal/smtpd"
)

var version = "dev"

// serverFailed is the SMTP server's failure channel; tests replace it.
var serverFailed = (*smtpd.Server).Failed

const metricsReadHeaderTimeout = 10 * time.Second

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)

	if err := run(ctx, os.Getenv, os.LookupEnv, os.Stderr, sighup); err != nil {
		stop()
		os.Exit(1)
	}
}

// run wires configuration, backend, observability and the SMTP server, and
// serves until ctx ends. It reports its own errors on stderr (as a log line
// once the logger exists) and returns them so that main can exit 1.
func run(ctx context.Context, getenv func(string) string, lookup func(string) (string, bool), stderr io.Writer, sighup <-chan os.Signal) error {
	cfg, err := config.Load(getenv, lookup)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "smtp-bridge: invalid configuration:\n%v\n", err)
		return err
	}
	log := observability.NewLogger(stderr, cfg.LogLevel)
	if host, ok := clearTextHost(cfg.Lettermint.APIURL); ok {
		log.Warn("the provider API URL is not https, the token is sent in clear text", "host", host)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := observability.NewMetrics(reg)
	health := &observability.Health{}

	client, err := backend.NewHTTPClient(cfg)
	if err != nil {
		log.Error("cannot build HTTP client", "error", err)
		return err
	}
	be, err := backend.New(cfg, client)
	if err != nil {
		log.Error("cannot create backend", "error", err)
		return err
	}
	srv, err := smtpd.New(cfg, be, log, metrics, health)
	if err != nil {
		log.Error("cannot create SMTP server", "error", err)
		return err
	}
	if err := srv.Start(); err != nil {
		log.Error("cannot start SMTP server", "error", err)
		return err
	}

	var metricsSrv *http.Server
	metricsErr := make(chan error, 1)
	metricsAddr := ""
	if cfg.MetricsListen != "" {
		l, err := net.Listen("tcp", cfg.MetricsListen)
		if err != nil {
			log.Error("cannot start metrics listener", "error", err)
			shutdown(srv, cfg.ShutdownGrace, log)
			return err
		}
		metricsAddr = l.Addr().String()
		metricsSrv = &http.Server{
			Handler:           observability.NewHandler(health, reg),
			ReadHeaderTimeout: metricsReadHeaderTimeout,
		}
		log.Info("metrics listener started", "addr", metricsAddr)
		go func() { metricsErr <- metricsSrv.Serve(l) }()
	}

	sub, tlsAddr, plain := srv.Addrs()
	limits := be.Limits()
	log.Info("smtp-bridge started",
		"version", version,
		"backend", be.Name(),
		"submission_addr", addrString(sub),
		"tls_addr", addrString(tlsAddr),
		"plain_addr", addrString(plain),
		"metrics_addr", metricsAddr,
		"max_message_bytes", orDefault(cfg.MaxMessageBytes, limits.MaxMessageBytes),
		"max_recipients", orDefault(int64(cfg.MaxRecipients), int64(limits.MaxRecipients)),
		"max_sessions", cfg.MaxSessions,
		"max_concurrent_messages", cfg.MaxConcurrentMessages,
		"shutdown_grace", cfg.ShutdownGrace.String(),
	)

	var runErr error
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-sighup:
			switch reloaded, err := srv.ReloadCertificate(); {
			case err != nil:
				log.Error("certificate reload failed, keeping the old certificate", "error", err)
			case !reloaded:
				log.Info("SIGHUP: no TLS listener, no certificate to reload")
			default:
				log.Info("certificate reloaded")
			}
		case err := <-serverFailed(srv):
			log.Error("SMTP listener failed, shutting down", "error", err)
			runErr = err
			break loop
		case err := <-metricsErr:
			if !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics listener stopped", "error", err)
				runErr = err
			}
			break loop
		}
	}

	log.Info("shutting down")
	shutdown(srv, cfg.ShutdownGrace, log)
	if metricsSrv != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := metricsSrv.Shutdown(stopCtx); err != nil {
			_ = metricsSrv.Close()
		}
	}
	log.Info("stopped")
	return runErr
}

// shutdown stops the SMTP server within the grace period. Running out of
// grace is expected operation: the remaining connections are closed and the
// process still exits normally.
func shutdown(srv *smtpd.Server, grace time.Duration, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Warn("grace period ended, closed remaining connections", "error", err)
	}
}

// clearTextHost returns the host of an http:// URL whose host is not
// loopback, and true; otherwise false. Config validation has already
// checked the URL.
func clearTextHost(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return "", false
	}
	host := u.Hostname()
	if host == "localhost" {
		return "", false
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsLoopback() {
		return "", false
	}
	return host, true
}

func addrString(a net.Addr) string {
	if a == nil {
		return ""
	}
	return a.String()
}

func orDefault(v, def int64) int64 {
	if v == 0 {
		return def
	}
	return v
}
