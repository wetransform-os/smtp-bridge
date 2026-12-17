package backend

import (
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/wetransform-os/smtp-bridge/internal/config"
)

func TestRegistry(t *testing.T) {
	b, err := New(&config.Config{Backend: "lettermint"}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if b.Name() != "lettermint" {
		t.Fatalf("name %q", b.Name())
	}
	if _, err := New(&config.Config{Backend: "nope"}, http.DefaultClient); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("err %v", err)
	}
}

func TestHTTPClientCABundle(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	noProxy := WithProxy(func(*http.Request) (*url.URL, error) { return nil, nil })

	without, err := NewHTTPClient(&config.Config{}, noProxy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := without.Get(srv.URL); err == nil {
		t.Fatal("private CA accepted without bundle")
	}

	with, err := NewHTTPClient(&config.Config{CABundle: caFile}, noProxy)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := with.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if _, err := NewHTTPClient(&config.Config{CABundle: filepath.Join(t.TempDir(), "missing.pem")}); err == nil {
		t.Fatal("missing bundle accepted")
	}
	bad := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(bad, []byte("not pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHTTPClient(&config.Config{CABundle: bad}); err == nil {
		t.Fatal("bundle without certificates accepted")
	}
}

func TestHTTPClientNoRedirects(t *testing.T) {
	c, err := NewHTTPClient(&config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect %v", err)
	}
}

func TestHTTPClientProxyDefault(t *testing.T) {
	c, err := NewHTTPClient(&config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	got := c.Transport.(*http.Transport).Proxy
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
		t.Fatal("default proxy is not ProxyFromEnvironment")
	}
	f := func(*http.Request) (*url.URL, error) { return nil, nil }
	c, err = NewHTTPClient(&config.Config{}, WithProxy(f))
	if err != nil {
		t.Fatal(err)
	}
	got = c.Transport.(*http.Transport).Proxy
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(f).Pointer() {
		t.Fatal("WithProxy not applied")
	}
}
