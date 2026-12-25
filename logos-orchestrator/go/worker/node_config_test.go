package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeConfig struct {
	values []ConfigEntry
	err    error
}

func (f *fakeConfig) Config(_ context.Context, id int64) (NodeConfig, error) {
	if id != 3 {
		return NodeConfig{}, sql.ErrNoRows
	}
	raw, err := json.Marshal(f.values)
	return NodeConfig{Revision: 1, Imported: true, Entries: raw}, errors.Join(err, f.err)
}
func (f *fakeConfig) ImportConfig(_ context.Context, id int64, values []ConfigEntry) (bool, ConfigEffects, error) {
	if id != 3 {
		return false, ConfigEffects{}, sql.ErrNoRows
	}
	if f.values != nil {
		return false, ConfigEffects{}, nil
	}
	f.values = values
	return true, ConfigEffects{}, f.err
}
func TestNodeConfigUsesOneBootstrapAndOrderedNormalizedModels(t *testing.T) {
	f := &fakeConfig{}
	a := API{NodeConfig: f, Identities: repository{}, AllowInsecure: true}
	m := http.NewServeMux()
	a.Routes(m)
	check := func(path, body string, want int) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest(http.MethodPost, nodePath+path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatal(w.Code, w.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	check("node-config/import", `{"shared_key":"worker-key","entries":[{"model_name":"m","foreign":3}]}`, 422)
	check("node-config/import", `{"shared_key":"worker-key","entries":[{"model_name":"m","capability":null}]}`, 422)
	check("node-config/import", `{"shared_key":"worker-key","entries":[{"model_name":" "},{"model_name":"m"},{"model_name":" m "}]}`, 400)
	input := `{"shared_key":"worker-key","entries":[{"model_name":" m ","capability":{"gpu_devices":"0","kv":4},"overrides":{"kv":5,"gpu_devices":"all"}},{"model_name":"n"}]}`
	out := check("node-config/import", input, 200)
	warn := out["warnings"].([]any)
	if out["imported"] != true || len(warn) != 2 || warn[0] != "m: 'gpu_devices' differs between capability ('0') and overrides ('all')" || f.values[0].Model != "m" || f.values[1].Model != "n" {
		t.Fatal(out, f.values)
	}
	if check("node-config/import", input, 200)["imported"] != false {
		t.Fatal("overwrote operator config")
	}
	check("node-config", `{"shared_key":"other"}`, 404)
	check("node-config", `{"shared_key":"worker-key"}`, 200)
	check("node-config/get", `{"logos_key":"ordinary","provider_id":3}`, 403)
	check("node-config/get", `{"logos_key":"administrator","provider_id":4}`, 404)
	if check("node-config/get", `{"logos_key":"administrator","provider_id":3}`, 200)["provider_id"] != 3.0 {
		t.Fatal("admin config lost provider identity")
	}
	a.AllowInsecure = false
	check("node-config/import", input, 400)
}
