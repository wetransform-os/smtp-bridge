// Package config loads the bridge configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the complete, validated bridge configuration.
type Config struct {
	Backend               string // SMTP_BRIDGE_BACKEND
	ListenSubmission      string // "" = off
	ListenTLS             string
	ListenPlain           string
	TLSCertFile           string
	TLSKeyFile            string
	Hostname              string
	MaxMessageBytes       int64 // 0 = backend default
	MaxRecipients         int   // 0 = backend default
	MaxSessions           int
	MaxConcurrentMessages int
	AllowedCIDRs          []netip.Prefix // empty = all
	ShutdownGrace         time.Duration
	CABundle              string
	MetricsListen         string
	LogLevel              slog.Level
	Lettermint            LettermintConfig
}

// LettermintConfig holds the SMTP_BRIDGE_LETTERMINT_ settings.
type LettermintConfig struct {
	APIURL            string
	APITimeout        time.Duration
	PreserveMessageID bool
	DefaultRoute      string
	AutoIdempotency   bool
}

const prefix = "SMTP_BRIDGE_"

// Load reads the configuration. getenv returns a variable's value; lookup
// tells whether it is set at all, so that "set to empty" (a listener turned
// off) differs from "unset" (the default applies). All problems are reported
// together. Error messages name the variable but never echo its value.
func Load(getenv func(string) string, lookup func(string) (string, bool)) (*Config, error) {
	var errs []error
	fail := func(name, msg string) {
		errs = append(errs, fmt.Errorf("%s%s: %s", prefix, name, msg))
	}

	str := func(name, def string) string {
		if v := getenv(prefix + name); v != "" {
			return v
		}
		return def
	}
	// listener: unset gives the default, set (even empty) wins.
	listener := func(name, def string) string {
		if v, ok := lookup(prefix + name); ok {
			return strings.TrimSpace(v)
		}
		return def
	}
	integer := func(name string, def, lowest int64) int64 {
		v := strings.TrimSpace(getenv(prefix + name))
		if v == "" {
			return def
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			fail(name, "not an integer")
			return def
		}
		if n < lowest {
			fail(name, fmt.Sprintf("must be at least %d", lowest))
			return def
		}
		return n
	}
	duration := func(name string, def time.Duration, positive bool) time.Duration {
		v := strings.TrimSpace(getenv(prefix + name))
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			fail(name, "not a valid duration (for example 30s)")
			return def
		}
		if positive && d <= 0 {
			fail(name, "must be a positive duration")
			return def
		}
		if d < 0 {
			fail(name, "must not be negative")
			return def
		}
		return d
	}
	boolean := func(name string, def bool) bool {
		switch strings.TrimSpace(getenv(prefix + name)) {
		case "":
			return def
		case "true", "1":
			return true
		case "false", "0":
			return false
		}
		fail(name, "not a boolean (use true, false, 1 or 0)")
		return def
	}

	c := &Config{
		Backend:          str("BACKEND", "lettermint"),
		ListenSubmission: listener("LISTEN_SUBMISSION", ":587"),
		ListenTLS:        listener("LISTEN_TLS", ""),
		ListenPlain:      listener("LISTEN_PLAIN", ""),
		TLSCertFile:      getenv(prefix + "TLS_CERT_FILE"),
		TLSKeyFile:       getenv(prefix + "TLS_KEY_FILE"),
		CABundle:         getenv(prefix + "CA_BUNDLE"),
		MetricsListen:    listener("METRICS_LISTEN", ":9090"),
	}

	c.Hostname = getenv(prefix + "HOSTNAME")
	if c.Hostname == "" {
		h, err := os.Hostname()
		if err != nil {
			fail("HOSTNAME", "not set and the system hostname is unavailable")
		}
		c.Hostname = h
	}

	c.MaxMessageBytes = integer("MAX_MESSAGE_BYTES", 0, 0)
	c.MaxRecipients = int(integer("MAX_RECIPIENTS", 0, 0))
	c.MaxSessions = int(integer("MAX_SESSIONS", 100, 1))
	c.MaxConcurrentMessages = int(integer("MAX_CONCURRENT_MESSAGES", 8, 1))
	c.ShutdownGrace = duration("SHUTDOWN_GRACE", 60*time.Second, false)

	if v := strings.TrimSpace(getenv(prefix + "ALLOWED_CIDRS")); v != "" {
		bad := false
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			p, err := netip.ParsePrefix(part)
			if err != nil {
				a, aerr := netip.ParseAddr(part)
				if aerr != nil {
					fail("ALLOWED_CIDRS", "an entry is neither a CIDR nor an IP address")
					bad = true
					break
				}
				if a.Zone() != "" {
					// The listener drops the peer's zone, so a zone never
					// had a meaning; with a prefix length it would also be
					// read as part of the zone name.
					fail("ALLOWED_CIDRS", "an entry must not carry a zone identifier")
					bad = true
					break
				}
				p = netip.PrefixFrom(a, a.BitLen())
			}
			// Client addresses are compared in their IPv4 form, so an
			// IPv4-mapped entry (::ffff:a.b.c.d) must be one too.
			if p.Addr().Is4In6() {
				if p.Bits() < 96 {
					fail("ALLOWED_CIDRS", "an IPv4-mapped prefix (::ffff:...) must be /96 or longer; write it as an IPv4 prefix")
					bad = true
					break
				}
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			c.AllowedCIDRs = append(c.AllowedCIDRs, p.Masked())
		}
		// An empty list would allow everyone: a setting must name an entry.
		if len(c.AllowedCIDRs) == 0 && !bad {
			fail("ALLOWED_CIDRS", "set but holds no entry (unset it to allow every client)")
		}
	}

	c.LogLevel = slog.LevelInfo
	if v := strings.TrimSpace(getenv(prefix + "LOG_LEVEL")); v != "" {
		if err := c.LogLevel.UnmarshalText([]byte(v)); err != nil {
			c.LogLevel = slog.LevelInfo
			fail("LOG_LEVEL", "unknown level (use debug, info, warn or error)")
		}
	}

	if c.ListenSubmission == "" && c.ListenTLS == "" && c.ListenPlain == "" {
		fail("LISTEN_SUBMISSION", "all of LISTEN_SUBMISSION, LISTEN_TLS and LISTEN_PLAIN are off; enable at least one listener")
	}
	if c.ListenSubmission != "" || c.ListenTLS != "" {
		if c.TLSCertFile == "" {
			fail("TLS_CERT_FILE", "required when the submission or TLS listener is on")
		}
		if c.TLSKeyFile == "" {
			fail("TLS_KEY_FILE", "required when the submission or TLS listener is on")
		}
	}

	lm := &c.Lettermint
	lm.APIURL = str("LETTERMINT_API_URL", "https://api.lettermint.co/v1")
	lm.APITimeout = duration("LETTERMINT_API_TIMEOUT", 30*time.Second, true)
	lm.PreserveMessageID = boolean("LETTERMINT_PRESERVE_MESSAGE_ID", true)
	lm.DefaultRoute = getenv(prefix + "LETTERMINT_DEFAULT_ROUTE")
	lm.AutoIdempotency = boolean("LETTERMINT_AUTO_IDEMPOTENCY", true)
	if msg := checkAPIURL(lm.APIURL); msg != "" {
		fail("LETTERMINT_API_URL", msg)
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return c, nil
}

// checkAPIURL returns a problem description, or "" when the URL is usable.
// It never includes the URL itself, which might carry credentials.
func checkAPIURL(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return "not a valid URL"
	case u.Scheme != "http" && u.Scheme != "https":
		return "must be an absolute http or https URL"
	case u.Host == "":
		return "must be an absolute URL with a host"
	case u.User != nil:
		return "must not contain credentials"
	case u.RawQuery != "" || u.ForceQuery:
		return "must not contain a query string"
	case u.Fragment != "":
		return "must not contain a fragment"
	}
	return ""
}
