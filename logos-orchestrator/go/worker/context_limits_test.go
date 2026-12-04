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

type windowFixture map[string]int

func (f windowFixture) readWindows(_ context.Context, query string) (map[string]ContextWindow, error) {
	f[query]++
	switch query {
	case cloudWindows:
		return map[string]ContextWindow{"mix": {Min: 2000, Max: 8000, Overall: 16384}}, nil
	case catalogWindows:
		return map[string]ContextWindow{"mix": {Min: 12, Max: 12, Overall: 12}, "cloud": {Min: 8192, Max: 8192, Overall: 8192}}, nil
	default:
		if f[query] == 1 {
			return nil, errors.New("temporary error")
		}
		return map[string]ContextWindow{"offline": {Overall: 64000}}, nil
	}
}
func TestContextWindowsMergeLiveLanesAndIndependentCachedSources(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.sessions[3] = &session{Snapshot: Snapshot{Runtime: map[string]json.RawMessage{
		"model_profiles": json.RawMessage(`{"mix":{"calibration_max_model_len":3000,"max_context_length":14000,"kv_cache_to_max_model_len_pairs":[{"max_model_len":32000}]},"idle":{"max_context_length":"4000"}}`),
		"lanes":          json.RawMessage(`[{"model":"mix","context_length":4096},{"model":"mix","context_length":2700,"backend_metrics":{"max_model_len":" 1024 "}},{"model":"mix","context_length":15000},{"model":"unknown","context_length":4096}]`)}}}
	f := windowFixture{}
	api := ContextWindows{Registry: r, Store: f, Secret: "test"}
	mux := http.NewServeMux()
	api.Routes(mux)
	for i := 0; i < 4; i++ {
		req := httptest.NewRequest(http.MethodGet, "/internal/model_context_windows", nil)
		if i > 0 {
			req.Header.Set("Authorization", "Bearer test")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if i == 0 {
			if w.Code != 401 || len(f) != 0 {
				t.Fatal(w.Code, f)
			}
			continue
		}
		var payload struct {
			Stats   map[string]ContextWindow
			Windows map[string]int
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || w.Code != 200 {
			t.Fatal(err, w.Code)
		}
		if payload.Stats["mix"] != (ContextWindow{Min: 1024, Max: 15000, Overall: 32000}) || payload.Windows["mix"] != 1024 || payload.Windows["cloud"] != 8192 || payload.Stats["idle"].Overall != 4000 {
			t.Fatal(payload)
		}
		if _, ok := payload.Stats["unknown"]; ok {
			t.Fatal("advertised unknown window")
		}
		if _, ok := payload.Windows["idle"]; ok {
			t.Fatal("advertised idle model as serving")
		}
		if i > 1 && payload.Stats["offline"].Overall != 64000 {
			t.Fatal(payload)
		}
	}
	if f[cloudWindows] != 1 || f[catalogWindows] != 1 || f[historicWindows] != 2 {
		t.Fatal(f)
	}
}

func TestLaneWindowPrecedence(t *testing.T) {
	stats := map[string]ContextWindow{}
	runtimeWindows(map[string]json.RawMessage{"model_profiles": json.RawMessage(`{"cal":{"calibration_max_model_len":"8000","max_context_length":"4000"},"native":{"max_context_length":"32000"}}`), "lanes": json.RawMessage(`[{"model":"cal","context_length":4096},{"model":"native"},{"model":"direct","context_length":128},{"model":"empty","backend_metrics":{"max_model_len":"invalid"}}]`)}, stats)
	if stats["cal"].Min != 8000 || stats["native"].Min != 32000 || stats["direct"].Min != 128 || len(stats) != 3 {
		t.Fatal(stats)
	}
}
