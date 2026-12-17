package smtpd

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// CertSource serves a TLS certificate loaded from files and re-reads them
// when either modification time changes. A failed reload keeps the old pair.
type CertSource struct {
	certFile, keyFile string
	log               *slog.Logger

	mu       sync.Mutex
	cert     *tls.Certificate
	certTime time.Time // mtimes last seen (loaded or attempted)
	keyTime  time.Time
}

// NewCertSource loads the pair and fails if it cannot be loaded.
func NewCertSource(certFile, keyFile string, log *slog.Logger) (*CertSource, error) {
	c := &CertSource{certFile: certFile, keyFile: keyFile, log: log}
	if err := c.Reload(); err != nil {
		return nil, err
	}
	return c, nil
}

// GetCertificate is a tls.Config.GetCertificate callback. It reloads the pair
// when either file's modification time changed since the last read. If the
// reload fails it logs an error and keeps serving the previous pair; the
// failed state is remembered, so the error is logged once per change.
func (c *CertSource) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	ct, kt, err := c.mtimes()
	if err != nil {
		c.log.Error("cannot stat TLS certificate files, keeping the previous certificate", "error", err)
		return c.cert, nil
	}
	if !ct.Equal(c.certTime) || !kt.Equal(c.keyTime) {
		if err := c.load(ct, kt); err != nil {
			c.log.Error("TLS certificate reload failed, keeping the previous certificate", "error", err)
		} else {
			c.log.Info("TLS certificate reloaded")
		}
	}
	return c.cert, nil
}

// Reload re-reads the pair unconditionally (for SIGHUP). On error the
// previous pair stays in use.
func (c *CertSource) Reload() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	ct, kt, err := c.mtimes()
	if err != nil {
		return err
	}
	return c.load(ct, kt)
}

func (c *CertSource) mtimes() (certTime, keyTime time.Time, err error) {
	ci, err := os.Stat(c.certFile)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("stat certificate: %w", err)
	}
	ki, err := os.Stat(c.keyFile)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("stat key: %w", err)
	}
	return ci.ModTime(), ki.ModTime(), nil
}

// load must be called with c.mu held. The mtimes are recorded even when the
// load fails, so a broken pair is not retried on every handshake.
func (c *CertSource) load(ct, kt time.Time) error {
	c.certTime, c.keyTime = ct, kt
	pair, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		return fmt.Errorf("load TLS certificate: %w", err)
	}
	c.cert = &pair
	return nil
}
