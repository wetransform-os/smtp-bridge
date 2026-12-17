// Package backend selects the provider backend and builds the shared HTTP client.
package backend

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"

	"github.com/wetransform-os/smtp-bridge/internal/backend/lettermint"
	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
)

// New returns the backend named by cfg.Backend.
func New(cfg *config.Config, httpClient *http.Client) (bridge.Backend, error) {
	switch cfg.Backend {
	case "lettermint":
		return lettermint.New(cfg.Lettermint, httpClient), nil
	default:
		return nil, fmt.Errorf("unknown backend %q", cfg.Backend)
	}
}

// ClientOption adjusts the transport of the client built by NewHTTPClient.
type ClientOption func(*http.Transport)

// WithProxy replaces the proxy function (default http.ProxyFromEnvironment).
func WithProxy(proxy func(*http.Request) (*url.URL, error)) ClientOption {
	return func(t *http.Transport) { t.Proxy = proxy }
}

// NewHTTPClient builds the HTTP client shared by all sends: proxy from the
// environment, extra root CAs from cfg.CABundle, no redirects, no retry.
func NewHTTPClient(cfg *config.Config, opts ...ClientOption) (*http.Client, error) {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("default transport is not an *http.Transport")
	}
	t = t.Clone()
	t.Proxy = http.ProxyFromEnvironment
	if cfg.CABundle != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		pem, err := os.ReadFile(cfg.CABundle) //nolint:gosec // path comes from the operator's configuration
		if err != nil {
			return nil, fmt.Errorf("read CA bundle: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("CA bundle contains no certificate")
		}
		t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	for _, o := range opts {
		o(t)
	}
	return &http.Client{
		Transport:     t,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}
