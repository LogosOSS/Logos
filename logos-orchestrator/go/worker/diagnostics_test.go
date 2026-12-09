package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type memoryProbes struct {
	entries []json.RawMessage
	name    string
	when    *time.Time
	text    *string
	err     error
}

func (s *memoryProbes) WriteProbe(_ context.Context, provider int64, model string, at *time.Time, summary []byte, text *string) error {
	if provider != 9 {
		return errors.New("wrong provider")
	}
	s.entries = append(s.entries, json.RawMessage(summary))
	s.name, s.when, s.text = model, at, text
	return s.err
}
func (s *memoryProbes) LocalProviders(context.Context) ([]LocalProvider, error) {
	return []LocalProvider{{ID: 9, Name: "test", Kind: "logosnode"}}, s.err
}
func (s *memoryProbes) ProbeLogs(context.Context, string) ([]json.RawMessage, error) {
	return s.entries, s.err
}
func TestCalibrationAndProviderViews(t *testing.T) {
	s := &memoryProbes{}
	event := json.RawMessage(`{"event":"calibration_probe_log","timestamp":"2026-01-02T03:04:05Z","model":" test ","details":"{\"success\":false,\"error\":\"oom\",\"log_text\":\"diagnostic\"}"}`)
	if err := captureProbe(t.Context(), s, 9, event); err != nil || s.name != "test" || s.when == nil || s.text == nil || *s.text != "diagnostic" || string(s.entries[0]) != `{"error":"oom","success":false}` {
		t.Fatal(s, err)
	}
	for _, ignore := range []string{`null`, `{"event":"other"}`, `{"event":"calibration_probe_log","model":"test","details":"null"}`} {
		if err := captureProbe(t.Context(), s, 9, json.RawMessage(ignore)); err != nil || len(s.entries) != 1 {
			t.Fatal(ignore, err)
		}
	}
	r := NewRegistry(time.Minute)
	r.sessions[9] = &session{Snapshot: Snapshot{Heartbeat: time.Now(), Runtime: map[string]json.RawMessage{"version_checksum": json.RawMessage(`"v1"`)}}, calibrating: true, connected: time.Now().Add(-time.Hour)}
	mux := http.NewServeMux()
	d := Diagnostics{Registry: r, Store: s, Secret: "test-only"}
	d.Routes(mux)
	call := func(path, key string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest("GET", "/internal/"+path, nil)
		req.Header.Set("Authorization", key)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s: %d %s", path, res.Code, res.Body.String())
		}
		return res.Body.Bytes()
	}
	call("provider_status", "", 401)
	var result struct{ Providers []localStatus }
	if err := json.Unmarshal(call("provider_status", "test-only", 200), &result); err != nil {
		t.Fatal(err)
	}
	node := result.Providers[0]
	if node.State != "online" || !node.Calibrating || node.Checksum == nil || *node.Checksum != "v1" {
		t.Fatal(node)
	}
	r.sessions[9].Heartbeat = time.Now().Add(-2 * time.Minute)
	if p := r.providerStatus(node.LocalProvider); p.Connected || p.State != "offline" || p.Heartbeat == nil {
		t.Fatal(p)
	}
	call("calibration_probe_logs", "test-only", 422)
	call("calibration_probe_logs?model_name=test", "test-only", 200)
	call("calibration_probe_logs/fetch?model_name=test", "test-only", 422)
	call("calibration_probe_logs/fetch?provider_id=10&model_name=test", "test-only", 503)
	s.err = errors.New("database connection lost")
	call("provider_status", "test-only", 503)
	call("calibration_probe_logs?model_name=test", "test-only", 503)
}
