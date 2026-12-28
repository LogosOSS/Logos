package inference

import (
	"net/http/httptest"
	"testing"
	"time"

	"logos.local/orchestrator/worker"
)

func TestLiveLogTracksSelectionBeforeSettlement(t *testing.T) {
	// Both providers can serve the same model. The first is only a prediction.
	other := newRoutingFixture(t)
	f := newRoutingFixture(t)
	f.exec("INSERT INTO model_provider(model_id,provider_id) VALUES($1,$2)", f.model, other.provider)
	f.exec("INSERT INTO api_key_provider_permissions(api_key_id,provider_id) VALUES($1,$2)", f.key.ID, other.provider)
	api := API{Workers: worker.NewRegistry(time.Minute)}
	choices := []deployment{
		{model: int64(f.model), name: f.name, provider: int64(f.provider), kind: "logosnode"},
		{model: int64(f.model), name: f.name, provider: int64(other.provider), kind: "logosnode"},
	}
	store := ledger{db: f.db, route: api.observeQueue(choices)}
	ctx := t.Context()
	req := httptest.NewRequest("POST", "/v1/completions", nil)
	req.Header.Set("Logos-Logging", "NO")
	rec, err := store.begin(ctx, f.key, req, []byte(`{"input":"synthetic"}`), "", time.Now(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	check := func(expected int, dispatched bool) {
		t.Helper()
		var ok bool
		err := f.db.QueryRowContext(ctx, `SELECT model_id=$2 AND provider_id IS NOT DISTINCT FROM $3
 AND (timestamp_forwarding IS NOT NULL)=$4 AND (timestamp_provider_call IS NOT NULL)=$4
 AND timestamp_provider_response IS NULL AND timestamp_response IS NULL AND result_status IS NULL
 AND utilization_at_arrival IS NULL AND available_vram_mb IS NULL
 AND input_payload IS NULL AND headers IS NULL AND client_ip IS NULL
 FROM log_entry WHERE request_id=$1`, rec.request, f.model, expected, dispatched).Scan(&ok)
		if err != nil || !ok {
			t.Errorf("live entry dispatched=%t has incorrect identity, timing or privacy: %v", dispatched, err)
		}
	}
	check(f.provider, false)
	if err := store.routed(ctx, rec, int64(f.model), int64(other.provider), true, false); err != nil {
		t.Fatal(err)
	}
	check(other.provider, true)
	// The queued request had no provider at arrival. Only the serving
	// worker's memory reading is available at dispatch.
	memory := int32(1024)
	if err := store.settle(ctx, rec, observation{availableVRAMMB: &memory}, "success", ""); err != nil {
		t.Fatal(err)
	}
	var settled bool
	err = f.db.QueryRowContext(ctx, `SELECT count(*)=1 AND bool_and(provider_id=$2 AND result_status='success' AND timestamp_response IS NOT NULL AND cost_finalized
 AND utilization_at_arrival IS NULL AND available_vram_mb IS NOT DISTINCT FROM 1024)
 FROM log_entry WHERE request_id=$1`, rec.request, other.provider).Scan(&settled)
	if err != nil || !settled {
		t.Errorf("final entry lost selected provider: %v", err)
	}
}
