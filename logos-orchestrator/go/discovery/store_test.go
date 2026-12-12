package discovery

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"logos.local/orchestrator/internal/testdb"
)

func TestCatalogTransactionAndVersionedReceipt(t *testing.T) {
	db, _ := testdb.Open(t)
	_, err := db.Exec(`CREATE TABLE providers(id int primary key,base_url text,provider_type text,api_key text,auth_name text,auth_format text,cloud_provider_type text);
 CREATE TABLE models(id serial primary key,name text,weight_latency int,weight_cost int,weight_quality int,weight_accuracy int,tags text,description text);
 CREATE TABLE model_provider(provider_id int,model_id int,endpoint text,azure_synced_endpoint text,azure_synced_provider_url text,PRIMARY KEY(model_id,provider_id));
 CREATE TABLE model_discovery_notifications(model_id int primary key);
 CREATE TABLE cloud_model_context(provider_id int,model_name text,context_current_min int,context_current_max int,context_overall int,updated_at timestamptz)`)
	if err != nil {
		t.Fatal(err)
	}
	var mode atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch mode.Load() {
		case 0:
			fmt.Fprint(w, `{"data":[{"id":"fixture","context_window":512}]}`)
		case 1:
			http.Error(w, "incomplete", 502)
		case 2:
			close(entered)
			<-release
			fmt.Fprint(w, `{"data":[{"id":"stale"}]}`)
		}
	}))
	defer srv.Close()
	p := provider{ID: 1, URL: srv.URL}
	if _, err := db.Exec("INSERT INTO providers(id,provider_type,base_url) VALUES(1,'cloud',$1)", p.URL); err != nil {
		t.Fatal(err)
	}
	s := New(db, "test", func() {})
	if err := s.syncProvider(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	mode.Store(1)
	if err := s.syncProvider(t.Context(), p); err == nil {
		t.Fatal("incomplete listing accepted")
	}
	var n int
	if err := db.QueryRow("SELECT context_overall FROM cloud_model_context WHERE model_name='fixture'").Scan(&n); err != nil || n != 512 {
		t.Fatal(n, err)
	}
	mode.Store(2)
	done := make(chan error, 1)
	go func() { done <- s.syncProvider(t.Context(), p) }()
	<-entered
	if err := s.syncProvider(t.Context(), p); err != nil {
		t.Error(err)
	}
	_, err = db.Exec("UPDATE providers SET api_key='rotated' WHERE id=1")
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || calls.Load() != 3 {
		t.Fatal(err, calls.Load())
	}
	var reply atomic.Int32
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			IDs []int `json:"model_ids"`
		}
		if r.URL.Path != "/internal/models_discovered" || r.Header.Get("Authorization") != "Bearer test" || json.NewDecoder(r.Body).Decode(&b) != nil || len(b.IDs) != 1 {
			t.Error("wrong receipt")
		}
		switch reply.Add(1) {
		case 1:
			w.WriteHeader(503)
		case 2:
			if _, err := db.Exec("UPDATE model_discovery_notifications SET model_id=model_id"); err != nil {
				t.Error(err)
			}
		}
	}))
	defer web.Close()
	s.web = web.URL
	for _, want := range []int{1, 1, 0} {
		_ = s.notify(t.Context())
		if err := db.QueryRow("SELECT count(*) FROM model_discovery_notifications").Scan(&n); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
}
