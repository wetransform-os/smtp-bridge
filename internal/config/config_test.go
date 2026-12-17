package config

import (
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func load(env map[string]string) (*Config, error) {
	return Load(
		func(k string) string { return env[k] },
		func(k string) (string, bool) { v, ok := env[k]; return v, ok },
	)
}

func withCert(env map[string]string) map[string]string {
	env["SMTP_BRIDGE_TLS_CERT_FILE"] = "/tls/tls.crt"
	env["SMTP_BRIDGE_TLS_KEY_FILE"] = "/tls/tls.key"
	return env
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := load(withCert(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	if cfg.Backend != "lettermint" || cfg.ListenSubmission != ":587" ||
		cfg.ListenTLS != "" || cfg.ListenPlain != "" ||
		cfg.Hostname != host || cfg.MaxMessageBytes != 0 || cfg.MaxRecipients != 0 ||
		cfg.MaxSessions != 100 || cfg.MaxConcurrentMessages != 8 ||
		len(cfg.AllowedCIDRs) != 0 || cfg.ShutdownGrace != 60*time.Second ||
		cfg.CABundle != "" || cfg.MetricsListen != ":9090" || cfg.LogLevel != slog.LevelInfo {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if cfg.TLSCertFile != "/tls/tls.crt" || cfg.TLSKeyFile != "/tls/tls.key" {
		t.Errorf("cert/key not read: %+v", cfg)
	}
	l := cfg.Lettermint
	if l.APIURL != "https://api.lettermint.co/v1" || l.APITimeout != 30*time.Second ||
		!l.PreserveMessageID || l.DefaultRoute != "" || !l.AutoIdempotency {
		t.Errorf("unexpected lettermint defaults: %+v", l)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Run("plain only without cert", func(t *testing.T) {
		cfg, err := load(map[string]string{
			"SMTP_BRIDGE_LISTEN_SUBMISSION": "",
			"SMTP_BRIDGE_LISTEN_PLAIN":      ":2525",
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ListenSubmission != "" || cfg.ListenPlain != ":2525" {
			t.Errorf("got %+v", cfg)
		}
	})
	t.Run("all values", func(t *testing.T) {
		cfg, err := load(withCert(map[string]string{
			"SMTP_BRIDGE_BACKEND":                        "lettermint",
			"SMTP_BRIDGE_LISTEN_SUBMISSION":              ":1587",
			"SMTP_BRIDGE_LISTEN_TLS":                     ":1465",
			"SMTP_BRIDGE_HOSTNAME":                       "mail.example.org",
			"SMTP_BRIDGE_MAX_MESSAGE_BYTES":              "1048576",
			"SMTP_BRIDGE_MAX_RECIPIENTS":                 "10",
			"SMTP_BRIDGE_MAX_SESSIONS":                   "5",
			"SMTP_BRIDGE_MAX_CONCURRENT_MESSAGES":        "2",
			"SMTP_BRIDGE_SHUTDOWN_GRACE":                 "5s",
			"SMTP_BRIDGE_CA_BUNDLE":                      "/ca.pem",
			"SMTP_BRIDGE_METRICS_LISTEN":                 ":9191",
			"SMTP_BRIDGE_LOG_LEVEL":                      "debug",
			"SMTP_BRIDGE_LETTERMINT_API_URL":             "http://localhost:8025/v1",
			"SMTP_BRIDGE_LETTERMINT_API_TIMEOUT":         "2s",
			"SMTP_BRIDGE_LETTERMINT_PRESERVE_MESSAGE_ID": "0",
			"SMTP_BRIDGE_LETTERMINT_DEFAULT_ROUTE":       "outbound",
			"SMTP_BRIDGE_LETTERMINT_AUTO_IDEMPOTENCY":    "false",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ListenSubmission != ":1587" || cfg.ListenTLS != ":1465" || cfg.Hostname != "mail.example.org" ||
			cfg.MaxMessageBytes != 1048576 || cfg.MaxRecipients != 10 || cfg.MaxSessions != 5 ||
			cfg.MaxConcurrentMessages != 2 || cfg.ShutdownGrace != 5*time.Second ||
			cfg.CABundle != "/ca.pem" || cfg.MetricsListen != ":9191" || cfg.LogLevel != slog.LevelDebug {
			t.Errorf("got %+v", cfg)
		}
		l := cfg.Lettermint
		if l.APIURL != "http://localhost:8025/v1" || l.APITimeout != 2*time.Second ||
			l.PreserveMessageID || l.DefaultRoute != "outbound" || l.AutoIdempotency {
			t.Errorf("got %+v", l)
		}
	})
	t.Run("allowed cidrs", func(t *testing.T) {
		cfg, err := load(withCert(map[string]string{
			"SMTP_BRIDGE_ALLOWED_CIDRS": "10.0.0.0/8, 192.0.2.1",
		}))
		if err != nil {
			t.Fatal(err)
		}
		want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.0.2.1/32")}
		if len(cfg.AllowedCIDRs) != 2 || cfg.AllowedCIDRs[0] != want[0] || cfg.AllowedCIDRs[1] != want[1] {
			t.Errorf("got %v", cfg.AllowedCIDRs)
		}
	})
	t.Run("empty cidrs mean no restriction", func(t *testing.T) {
		for _, v := range []string{"", "  "} {
			cfg, err := load(withCert(map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": v}))
			if err != nil || cfg.AllowedCIDRs != nil {
				t.Errorf("%q: %v %v", v, cfg.AllowedCIDRs, err)
			}
		}
	})
	t.Run("ipv4-mapped entries become ipv4", func(t *testing.T) {
		cfg, err := load(withCert(map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": "::ffff:192.0.2.1, ::ffff:192.0.2.0/120, ::ffff:0:0/96"}))
		if err != nil {
			t.Fatal(err)
		}
		want := []netip.Prefix{
			netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("0.0.0.0/0"),
		}
		if !slices.Equal(cfg.AllowedCIDRs, want) {
			t.Errorf("got %v, want %v", cfg.AllowedCIDRs, want)
		}
	})
	t.Run("ipv6 bare ip", func(t *testing.T) {
		cfg, err := load(withCert(map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": "2001:db8::1"}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.AllowedCIDRs[0] != netip.MustParsePrefix("2001:db8::1/128") {
			t.Errorf("got %v", cfg.AllowedCIDRs)
		}
	})
	t.Run("bools", func(t *testing.T) {
		for in, want := range map[string]bool{"true": true, "1": true, "false": false, "0": false} {
			cfg, err := load(withCert(map[string]string{"SMTP_BRIDGE_LETTERMINT_AUTO_IDEMPOTENCY": in}))
			if err != nil {
				t.Fatalf("%s: %v", in, err)
			}
			if cfg.Lettermint.AutoIdempotency != want {
				t.Errorf("%s: got %v", in, cfg.Lettermint.AutoIdempotency)
			}
		}
	})
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		cert bool
		want []string
	}{
		{"all listeners off", map[string]string{
			"SMTP_BRIDGE_LISTEN_SUBMISSION": "",
		}, false, []string{"SMTP_BRIDGE_LISTEN_"}},
		{"submission without cert", map[string]string{}, false,
			[]string{"SMTP_BRIDGE_TLS_CERT_FILE", "SMTP_BRIDGE_TLS_KEY_FILE"}},
		{"tls without key", map[string]string{
			"SMTP_BRIDGE_LISTEN_SUBMISSION": "",
			"SMTP_BRIDGE_LISTEN_TLS":        ":465",
			"SMTP_BRIDGE_TLS_CERT_FILE":     "/c",
		}, false, []string{"SMTP_BRIDGE_TLS_KEY_FILE"}},
		{"bad duration", map[string]string{"SMTP_BRIDGE_SHUTDOWN_GRACE": "soon"}, true, []string{"SMTP_BRIDGE_SHUTDOWN_GRACE"}},
		{"bad int", map[string]string{"SMTP_BRIDGE_MAX_SESSIONS": "many"}, true, []string{"SMTP_BRIDGE_MAX_SESSIONS"}},
		{"bad bool", map[string]string{"SMTP_BRIDGE_LETTERMINT_PRESERVE_MESSAGE_ID": "yes"}, true, []string{"SMTP_BRIDGE_LETTERMINT_PRESERVE_MESSAGE_ID"}},
		{"bad cidr", map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": "10.0.0.0/8, nope"}, true, []string{"SMTP_BRIDGE_ALLOWED_CIDRS"}},
		{"cidrs only separator", map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": ","}, true, []string{"SMTP_BRIDGE_ALLOWED_CIDRS", "no entry"}},
		{"cidrs only separators and spaces", map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": " , , "}, true, []string{"SMTP_BRIDGE_ALLOWED_CIDRS", "no entry"}},
		{"cidrs zone with prefix", map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": "fe80::%eth0/64"}, true, []string{"SMTP_BRIDGE_ALLOWED_CIDRS", "zone identifier"}},
		{"cidrs mapped zone with prefix", map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": "::ffff:192.0.2.0%eth0/120"}, true, []string{"SMTP_BRIDGE_ALLOWED_CIDRS", "zone identifier"}},
		{"cidrs zone", map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": "fe80::1%eth0"}, true, []string{"SMTP_BRIDGE_ALLOWED_CIDRS", "must not carry a zone identifier"}},
		{"cidrs mapped prefix shorter than 96", map[string]string{"SMTP_BRIDGE_ALLOWED_CIDRS": "::ffff:0:0/95"}, true, []string{"SMTP_BRIDGE_ALLOWED_CIDRS", "/96"}},
		{"sessions zero", map[string]string{"SMTP_BRIDGE_MAX_SESSIONS": "0"}, true, []string{"SMTP_BRIDGE_MAX_SESSIONS"}},
		{"concurrent zero", map[string]string{"SMTP_BRIDGE_MAX_CONCURRENT_MESSAGES": "0"}, true, []string{"SMTP_BRIDGE_MAX_CONCURRENT_MESSAGES"}},
		{"negative bytes", map[string]string{"SMTP_BRIDGE_MAX_MESSAGE_BYTES": "-1"}, true, []string{"SMTP_BRIDGE_MAX_MESSAGE_BYTES"}},
		{"negative recipients", map[string]string{"SMTP_BRIDGE_MAX_RECIPIENTS": "-1"}, true, []string{"SMTP_BRIDGE_MAX_RECIPIENTS"}},
		{"timeout zero", map[string]string{"SMTP_BRIDGE_LETTERMINT_API_TIMEOUT": "0s"}, true, []string{"SMTP_BRIDGE_LETTERMINT_API_TIMEOUT"}},
		{"timeout negative", map[string]string{"SMTP_BRIDGE_LETTERMINT_API_TIMEOUT": "-5s"}, true, []string{"SMTP_BRIDGE_LETTERMINT_API_TIMEOUT"}},
		{"bad log level", map[string]string{"SMTP_BRIDGE_LOG_LEVEL": "loud"}, true, []string{"SMTP_BRIDGE_LOG_LEVEL"}},
		{"url relative", map[string]string{"SMTP_BRIDGE_LETTERMINT_API_URL": "/v1"}, true, []string{"SMTP_BRIDGE_LETTERMINT_API_URL"}},
		{"url scheme", map[string]string{"SMTP_BRIDGE_LETTERMINT_API_URL": "ftp://example.com/v1"}, true, []string{"SMTP_BRIDGE_LETTERMINT_API_URL"}},
		{"url no host", map[string]string{"SMTP_BRIDGE_LETTERMINT_API_URL": "https:///v1"}, true, []string{"SMTP_BRIDGE_LETTERMINT_API_URL"}},
		{"url credentials", map[string]string{"SMTP_BRIDGE_LETTERMINT_API_URL": "https://user:pw@example.com/v1"}, true, []string{"SMTP_BRIDGE_LETTERMINT_API_URL"}}, //nolint:gosec // deliberately invalid test input
		{"url query", map[string]string{"SMTP_BRIDGE_LETTERMINT_API_URL": "https://example.com/v1?a=b"}, true, []string{"SMTP_BRIDGE_LETTERMINT_API_URL"}},
		{"url fragment", map[string]string{"SMTP_BRIDGE_LETTERMINT_API_URL": "https://example.com/v1#x"}, true, []string{"SMTP_BRIDGE_LETTERMINT_API_URL"}},
		{"several at once", map[string]string{
			"SMTP_BRIDGE_MAX_SESSIONS":   "0",
			"SMTP_BRIDGE_LOG_LEVEL":      "loud",
			"SMTP_BRIDGE_SHUTDOWN_GRACE": "x",
		}, true, []string{"SMTP_BRIDGE_MAX_SESSIONS", "SMTP_BRIDGE_LOG_LEVEL", "SMTP_BRIDGE_SHUTDOWN_GRACE"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := tt.env
			if tt.cert {
				env = withCert(env)
			}
			cfg, err := load(env)
			if err == nil {
				t.Fatalf("expected error, got %+v", cfg)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not name %s", err, w)
				}
			}
		})
	}
}
