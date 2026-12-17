package observability_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/wetransform-os/smtp-bridge/internal/observability"
)

func TestLogTransactionFields(t *testing.T) {
	var buf bytes.Buffer
	l := observability.NewLogger(&buf, slog.LevelInfo)

	observability.LogTransaction(l, observability.Transaction{
		Backend:        "lettermint",
		CredentialFP:   "0a1b2c3d",
		ClientIP:       "192.0.2.10",
		SenderDomain:   "example.org",
		Recipients:     3,
		SizeBytes:      2048,
		Result:         "sent",
		SMTPCode:       250,
		EnhancedCode:   "2.0.0",
		Reason:         "test_reason",
		ProviderStatus: 202,
		ProviderCode:   "ok",
		ProviderReason: "accepted",
		ProviderFields: []string{"to", "subject"},
		RetryAfter:     "30",
		MessageID:      "msg-1",
		Duration:       1500 * time.Millisecond,
	})

	if strings.Count(buf.String(), "\n") != 1 {
		t.Fatalf("want exactly one line, got %q", buf.String())
	}
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"msg":             "transaction",
		"level":           "INFO",
		"backend":         "lettermint",
		"credential_fp":   "0a1b2c3d",
		"client_ip":       "192.0.2.10",
		"sender_domain":   "example.org",
		"recipients":      float64(3),
		"size_bytes":      float64(2048),
		"result":          "sent",
		"smtp_code":       float64(250),
		"enhanced_code":   "2.0.0",
		"reason":          "test_reason",
		"provider_status": float64(202),
		"provider_code":   "ok",
		"provider_reason": "accepted",
		"retry_after":     "30",
		"message_id":      "msg-1",
		"duration_ms":     float64(1500),
	}
	for k, v := range want {
		if !reflect.DeepEqual(m[k], v) {
			t.Errorf("key %q = %#v, want %#v", k, m[k], v)
		}
	}
	if !reflect.DeepEqual(m["provider_fields"], []any{"to", "subject"}) {
		t.Errorf("provider_fields = %#v", m["provider_fields"])
	}
	if _, ok := m["time"]; !ok {
		t.Error("missing time")
	}

	// The struct has no field that could carry a subject, address or reply text.
	typ := reflect.TypeOf(observability.Transaction{})
	for i := 0; i < typ.NumField(); i++ {
		n := strings.ToLower(typ.Field(i).Name)
		for _, bad := range []string{"subject", "body", "address", "reply", "recipient_addr", "username", "password", "token"} {
			if strings.Contains(n, bad) {
				t.Errorf("field %s must not exist", typ.Field(i).Name)
			}
		}
	}
}

func TestLogTransactionLevels(t *testing.T) {
	for result, level := range map[string]string{"sent": "INFO", "tempfail": "WARN", "permfail": "WARN"} {
		var buf bytes.Buffer
		observability.LogTransaction(observability.NewLogger(&buf, slog.LevelDebug), observability.Transaction{Result: result})
		var m map[string]any
		if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if m["level"] != level {
			t.Errorf("%s: level = %v, want %s", result, m["level"], level)
		}
	}
}

func TestMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := observability.NewMetrics(reg)

	m.SessionOpened()
	m.SessionOpened()
	m.SessionClosed()
	m.Message("sent", 100)
	m.Message("tempfail", 200)
	m.BackendRequest("lettermint", 202, 50*time.Millisecond)
	m.BackendRequest("lettermint", 0, time.Second)

	fams, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	labels := map[string]map[string]bool{}
	for _, f := range fams {
		byName[f.GetName()] = len(f.GetMetric())
		labels[f.GetName()] = map[string]bool{}
		for _, mt := range f.GetMetric() {
			for _, lp := range mt.GetLabel() {
				labels[f.GetName()][lp.GetName()+"="+lp.GetValue()] = true
			}
		}
		if f.GetName() == "smtp_bridge_sessions_active" && f.GetMetric()[0].GetGauge().GetValue() != 1 {
			t.Errorf("sessions_active = %v, want 1", f.GetMetric()[0].GetGauge().GetValue())
		}
	}
	for _, name := range []string{
		"smtp_bridge_sessions_active",
		"smtp_bridge_messages_total",
		"smtp_bridge_backend_requests_total",
		"smtp_bridge_backend_request_duration_seconds",
		"smtp_bridge_message_size_bytes",
	} {
		if _, ok := byName[name]; !ok {
			t.Errorf("missing family %s", name)
		}
	}
	for _, l := range []string{"result=sent", "result=tempfail"} {
		if !labels["smtp_bridge_messages_total"][l] {
			t.Errorf("missing label %s", l)
		}
	}
	for _, l := range []string{"backend=lettermint", "status=202", "status=error"} {
		if !labels["smtp_bridge_backend_requests_total"][l] {
			t.Errorf("missing label %s", l)
		}
	}
}

func TestHealthEndpoints(t *testing.T) {
	h := &observability.Health{}
	srv := httptest.NewServer(observability.NewHandler(h, prometheus.NewRegistry()))
	defer srv.Close()

	get := func(path string) int {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	check := func(path string, want int) {
		t.Helper()
		if got := get(path); got != want {
			t.Errorf("%s = %d, want %d", path, got, want)
		}
	}

	check("/healthz", 200)
	check("/readyz", 503)
	h.SetReady(true)
	check("/readyz", 200)
	check("/healthz", 200)
	check("/metrics", 200)
	h.SetReady(false)
	check("/readyz", 503)
	check("/healthz", 200)
}
