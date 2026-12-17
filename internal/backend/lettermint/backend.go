package lettermint

import (
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
)

const (
	username        = "lettermint"
	maxRecipients   = 50
	maxMessageBytes = 41943040 // 40 MiB of raw DATA
	maxResponseBody = 1 << 20  // 1 MiB
)

// tokenPattern is the SDK's pattern for project sending tokens.
var tokenPattern = regexp.MustCompile(`^lm_[0-9A-Za-z]+$`)

// Backend sends messages through the Lettermint API.
type Backend struct {
	cfg        config.LettermintConfig
	httpClient *http.Client
}

// New returns the Lettermint backend. It works on a copy of httpClient, whose
// transport it wraps to record the response status and to limit the response
// body; the caller's client is not changed. A nil client means a default one.
func New(cfg config.LettermintConfig, httpClient *http.Client) *Backend {
	var c http.Client
	if httpClient != nil {
		c = *httpClient
	}
	next := c.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.Transport = &recordingTransport{next: next}
	return &Backend{cfg: cfg, httpClient: &c}
}

// Name returns "lettermint".
func (*Backend) Name() string { return "lettermint" }

// Limits returns the default submission limits.
func (*Backend) Limits() bridge.Limits {
	return bridge.Limits{MaxRecipients: maxRecipients, MaxMessageBytes: maxMessageBytes}
}

// credential holds the project token.
type credential struct{ token string }

func (c credential) Fingerprint() string { return bridge.Fingerprint(c.token) }

// Authenticate checks the shape of the credential only.
func (*Backend) Authenticate(user, password string) (bridge.Credential, error) {
	if !strings.EqualFold(user, username) || !tokenPattern.MatchString(password) {
		return nil, bridge.ErrBadCredentials
	}
	return credential{token: password}, nil
}

// readCloser limits what is read while keeping the body's Close.
type readCloser struct {
	io.Reader
	io.Closer
}

func limitBody(body io.ReadCloser) io.ReadCloser {
	return readCloser{Reader: io.LimitReader(body, maxResponseBody), Closer: body}
}
