package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestBatchSelection(t *testing.T) {
	first := batchProvider{id: 1, name: "First"}
	second := batchProvider{id: 2, name: "Second"}
	cloud := batchProvider{id: 2, kind: "azure"}
	both := []batchProvider{first, second}
	ds := []batchModel{{name: "demo", provider: 1}, {name: "demo", provider: 2}, {name: "local"}, {name: "refused", provider: 1, eligible: sql.NullBool{Valid: true}}, {name: "probed", provider: 2, azureName: "mapped", eligible: sql.NullBool{Valid: true, Bool: true}}}
	for _, tc := range []struct {
		name              string
		providers         []batchProvider
		pin, mode, models string
		want, status      int
		code              string
	}{
		{"no candidates", nil, "", "provider", "demo", 0, 501, "batch_api_not_supported"},
		{"one candidate", both[:1], "", "", "demo", 1, 0, ""},
		{"ambiguous", both, "", "auto", "demo", 0, 400, "multiple_batch_providers"},
		{"pinned by name", both, "sEcOnD", "auto", "demo", 2, 0, ""},
		{"pinned by ID", both, "1", "", "demo", 1, 0, ""},
		{"unavailable provider", both, "unavailable", "", "demo", 0, 403, "batch_provider_not_authorized"},
		{"worker only", both[:1], "", "auto", "local", 0, 0, ""},
		{"no provider support", nil, "", "auto", "demo", 0, 0, ""},
		{"previously refused", both[:1], "", "", "refused", 0, 0, ""},
		{"explicitly required", both[:1], "", "provider", "refused", 0, 400, "model_not_available_for_batch"},
		{"not probed", []batchProvider{cloud}, "", "auto", "demo", 0, 0, ""},
		{"not probed and forced", []batchProvider{cloud}, "", "provider", "demo", 0, 400, "model_not_available_for_batch"},
		{"probed", []batchProvider{cloud}, "", "auto", "probed", 2, 0, ""},
		{"two models", []batchProvider{cloud}, "", "auto", "probed,demo", 0, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := chooseBatchProvider(tc.providers, tc.pin, tc.mode, strings.Split(tc.models, ","), ds)
			if tc.status != 0 {
				checkBatchFailure(t, err, tc.status, tc.code)
				return
			}
			if err != nil || tc.want == 0 && p != nil || tc.want != 0 && (p == nil || p.id != tc.want) {
				t.Fatalf("selection failed: %v, want %d", err, tc.want)
			}
		})
	}
	h := make(http.Header)
	h.Set("x-logos-batch-execution", "LOGOS")
	// Local execution and denied model grants must both skip provider discovery.
	target, err := selectBatchTarget(t.Context(), nil, gatewayKey{}, h, []string{"demo"}, ds)
	if err != nil || target != nil {
		t.Fatal("unexpected provider lookup", err)
	}
	_, err = selectBatchTarget(t.Context(), nil, gatewayKey{}, h, []string{"missing"}, ds)
	checkBatchFailure(t, err, 403, "model_not_permitted")
}

type batchProbeStore struct {
	priceStub
	writes  int
	capable bool
}

func (s *batchProbeStore) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *batchProbeStore) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if !strings.Contains(query, "provider_batch_capability") || len(args) != 3 || args[0].Value != int64(1) {
		return nil, errors.New("unexpected capability update")
	}
	s.writes++
	s.capable = args[1].Value == true
	return driver.RowsAffected(1), nil
}

func TestBatchCapabilityFreshness(t *testing.T) {
	t.Setenv("LOGOS_BATCH_CAPABILITY_TTL_HOURS", "2")
	store := new(batchProbeStore)
	db := sql.OpenDB(store)
	defer db.Close()
	g := Gateway{db: db}
	calls := 0
	status := http.StatusOK
	g.client.Transport = relayRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != "GET" || req.URL.RequestURI() != "/v1/batches?limit=1" {
			t.Errorf("unexpected probe %s %s", req.Method, req.URL.RequestURI())
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	p := batchProvider{id: 1, base: "https://synthetic.example", capable: sql.NullBool{Valid: true}, checked: sql.NullTime{Time: time.Now(), Valid: true}}
	if g.batchCapable(t.Context(), p) || calls != 0 || store.writes != 0 {
		t.Fatal("reprobed fresh negative result")
	}
	p.checked.Time = time.Now().Add(-3 * time.Hour)
	if !g.batchCapable(t.Context(), p) || calls != 1 || store.writes != 1 || !store.capable {
		t.Fatal("stale capability not refreshed")
	}
	status = http.StatusNotFound
	p.checked.Valid = false
	if g.batchCapable(t.Context(), p) || calls != 2 || store.writes != 2 || store.capable {
		t.Fatal("unavailable provider remained eligible")
	}
}

func TestBatchStoredInputGrants(t *testing.T) {
	p := batchProvider{id: 1, base: "https://synthetic.example"}
	catalog := []batchModel{{provider: 1, name: "demo", azureName: "mapped"}, {provider: 2, name: "other"}}
	for _, tc := range []struct {
		name, body string
		status     int
		code       string
	}{
		{"clean", `{"model":"demo"}`, 0, ""},
		{"mapped", `{"model":"mapped"}`, 0, ""},
		{"stateful", `{"model":"demo","previous_response_id":"old"}`, 400, "invalid_batch_line"},
		{"different provider", `{"model":"other"}`, 403, "model_not_permitted"},
		{"missing image grant", `{"model":"demo","tools":[{"type":"image_generation","model":"image"}]}`, 403, "model_not_permitted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := Gateway{}
			calls := 0
			g.client.Transport = relayRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != "GET" || req.URL.Path != "/v1/files/input/content" {
					t.Error("unexpected request")
				}
				line := `{"custom_id":"one","method":"POST","url":"/v1/responses","body":` + tc.body + `}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(line))}, nil
			})
			file := batchOwner{upstream: "input"}
			err := verifyBatchInput(t.Context(), &g, p, &file, catalog, "responses")
			if tc.status != 0 {
				checkBatchFailure(t, err, tc.status, tc.code)
			} else if err != nil || len(file.billing) != 1 {
				t.Errorf("missing accounting metadata: %v", err)
			}
			if calls != 1 {
				t.Errorf("read %d times", calls)
			}
		})
	}
}

func TestBatchResultAliases(t *testing.T) {
	id := batchResultID(1, "output")
	if !strings.HasPrefix(id, "file-lg-") || id != batchResultID(1, "output") || id == batchResultID(2, "output") {
		t.Fatal("result file IDs must be stable and provider-specific")
	}
}
