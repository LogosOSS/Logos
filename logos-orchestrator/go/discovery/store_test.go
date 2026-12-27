package discovery

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/orchestrator/internal/testdb"
)

func catalogDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db, _ := testdb.Open(t)
	_, err := db.Exec(`CREATE TABLE providers(id int primary key,base_url text,provider_type text,api_key text,auth_name text,auth_format text,cloud_provider_type text);
 CREATE TABLE models(id serial primary key,name text,weight_latency int,weight_cost int,weight_quality int,weight_accuracy int,tags text,description text);
 CREATE TABLE model_provider(provider_id int,model_id int,endpoint text,azure_synced_endpoint text,azure_synced_provider_url text,cloud_synced_provider_url text,cloud_synced_model_name text,PRIMARY KEY(model_id,provider_id));
 CREATE TABLE model_discovery_notifications(model_id int primary key);
 CREATE TABLE provider_model_batch_eligibility(provider_id int,model_id int,eligible boolean,detail text,checked_at timestamptz,source text,batch_deployment text,batch_deployment_ids jsonb,primary key(provider_id,model_id));
 CREATE TABLE cloud_model_context(provider_id int,model_name text,context_current_min int,context_current_max int,context_overall int,updated_at timestamptz)`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestCloudSyncConfirmsOnlyDefaultRoutes(t *testing.T) {
	db := catalogDatabase(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"existing"},{"id":"new"},{"id":"custom"}]}`)
	}))
	defer srv.Close()
	p := provider{ID: 1, URL: srv.URL + "/v1"}
	if _, err := db.Exec("INSERT INTO providers(id,provider_type,base_url) VALUES(1,'cloud',$1)", p.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO models(name) VALUES ('existing'),('custom');
        INSERT INTO model_provider(provider_id,model_id,endpoint)
        SELECT 1,id,CASE WHEN name='custom' THEN 'https://example.test/override' END FROM models`); err != nil {
		t.Fatal(err)
	}
	s := New(db, "test", func() {})
	for _, wantNotifications := range []int{1, 0} {
		if err := s.syncProvider(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		var confirmed, custom, notifications int
		err := db.QueryRow(`SELECT
            count(*) FILTER(WHERE m.name IN ('existing','new') AND mp.cloud_synced_provider_url=$1 AND mp.cloud_synced_model_name=m.name),
            count(*) FILTER(WHERE m.name='custom' AND mp.endpoint='https://example.test/override' AND mp.cloud_synced_provider_url IS NULL AND mp.cloud_synced_model_name IS NULL),
            (SELECT count(*) FROM model_discovery_notifications)
            FROM model_provider mp JOIN models m ON m.id=mp.model_id WHERE mp.provider_id=1`, p.URL).Scan(&confirmed, &custom, &notifications)
		if err != nil || confirmed != 2 || custom != 1 || notifications != wantNotifications {
			t.Fatal(confirmed, custom, notifications, err)
		}
		if _, err = db.Exec("DELETE FROM model_discovery_notifications"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCatalogTransactionAndVersionedReceipt(t *testing.T) {
	db := catalogDatabase(t)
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
	_, err := db.Exec("UPDATE providers SET api_key='rotated' WHERE id=1")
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

func TestAzureRefreshReplacesRetiredBatchDeployment(t *testing.T) {
	useDefaultBatchProbing(t)
	t.Run("chat", func(t *testing.T) { checkAzureRefresh(t, "fixture") })
	t.Run("image", func(t *testing.T) { checkAzureRefresh(t, "sample-image") })
}

func azureTestProvider(t *testing.T, db *sql.DB, baseURL string) provider {
	t.Helper()
	p := provider{ID: 7, URL: baseURL, Key: "fixture", Kind: "azure"}
	if _, err := db.Exec("INSERT INTO providers(id,base_url,provider_type,api_key,cloud_provider_type) VALUES($1,$2,'cloud',$3,$4)", p.ID, p.URL, p.Key, p.Kind); err != nil {
		t.Fatal(err)
	}
	return p
}

func azureCatalogServer(t *testing.T, modelName string, version, admissions *atomic.Int32) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/openai/deployments":
			fmt.Fprintf(w, `{"data":[{"id":"interactive","model":%q},{"id":"batch-%d","model":%q}]}`, modelName, version.Load(), modelName)
		case "/internal/provider-spend/status":
			admissions.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/openai/v1/files":
			file, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				http.Error(w, "invalid file", 400)
				return
			}
			defer file.Close()
			var input struct{ Body struct{ Model string } }
			if err := json.NewDecoder(file).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "invalid input", 400)
				return
			}
			fmt.Fprintf(w, `{"id":%q}`, "file-"+input.Body.Model)
		case "/openai/v1/batches":
			var b struct {
				Input string `json:"input_file_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
				return
			}
			if b.Input == "file-interactive" {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":{"code":"invalid_deployment_type"}}`)
			} else {
				fmt.Fprint(w, `{"id":"probe-batch","status":"in_progress"}`)
			}
		default:
			if r.Method != http.MethodDelete && r.URL.Path != "/openai/v1/batches/probe-batch/cancel" {
				t.Errorf("unexpected operation %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("LOGOS_INFERENCE_GATEWAY_URL", server.URL)
	return server.URL
}

func checkAzureRefresh(t *testing.T, modelName string) {
	db := catalogDatabase(t)
	var version, admissions atomic.Int32
	p := azureTestProvider(t, db, azureCatalogServer(t, modelName, &version, &admissions))
	if modelName == "sample-image" {
		if _, err := db.Exec(`INSERT INTO models(name) VALUES ('sample-image');
			INSERT INTO model_provider(provider_id,model_id) SELECT 7,id FROM models;
			INSERT INTO provider_model_batch_eligibility(provider_id,model_id,eligible,detail,source,checked_at)
			SELECT 7,id,false,'interactive: The Batch API does not run images/generations requests.','probe',now() FROM models`); err != nil {
			t.Fatal(err)
		}
	}
	op, _ := azureOperation(modelName)
	service := New(db, "test", func() {})
	for _, tc := range []struct{ version, admissions int32 }{{1, 4}, {1, 4}, {2, 8}, {2, 8}} {
		version.Store(tc.version)
		if err := service.syncProvider(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		var endpoint, preferred string
		var ids []byte
		err := db.QueryRow(`SELECT mp.endpoint,e.batch_deployment,e.batch_deployment_ids FROM model_provider mp
     JOIN provider_model_batch_eligibility e USING(provider_id,model_id)
     WHERE mp.provider_id=$1 AND e.eligible AND e.source='probe'`, p.ID).Scan(&endpoint, &preferred, &ids)
		want := fmt.Sprintf("batch-%d", tc.version)
		if err != nil || preferred != want || string(ids) != fmt.Sprintf("[%q]", want) || !strings.Contains(endpoint, "/deployments/interactive/"+op) || admissions.Load() != tc.admissions {
			t.Fatal(preferred, string(ids), endpoint, admissions.Load(), err)
		}
	}
}

func TestAzureSyncWithoutBatchProbes(t *testing.T) {
	t.Setenv("LOGOS_AZURE_BATCH_PROBE_ENABLED", "false")
	db := catalogDatabase(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/openai/deployments" {
			t.Errorf("unexpected request during catalog sync: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"interactive","model":"fixture"}]}`)
	}))
	defer server.Close()
	t.Setenv("LOGOS_INFERENCE_GATEWAY_URL", server.URL)
	p := azureTestProvider(t, db, server.URL)
	if err := New(db, "test", func() {}).syncProvider(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	var endpoint string
	err := db.QueryRow("SELECT endpoint FROM model_provider WHERE provider_id=$1", p.ID).Scan(&endpoint)
	if err != nil || !strings.Contains(endpoint, "/deployments/interactive/") {
		t.Fatal(endpoint, err)
	}
}

func TestAzureCatalogSurvivesFailedEligibilityWrite(t *testing.T) {
	useDefaultBatchProbing(t)
	for _, scenario := range []string{"new deployment", "retired deployment"} {
		t.Run(scenario, func(t *testing.T) {
			db := catalogDatabase(t)
			var version, admissions atomic.Int32
			p := azureTestProvider(t, db, azureCatalogServer(t, "fixture", &version, &admissions))
			service := New(db, "test", func() {})
			syncCatalog := func(v int32) {
				t.Helper()
				version.Store(v)
				if err := service.syncProvider(t.Context(), p); err != nil {
					t.Errorf("catalog refresh failed: %v", err)
				}
			}
			if scenario == "retired deployment" {
				syncCatalog(1)
				checkAzureCatalog(t, db, p.ID, "batch-1")
			}
			if _, err := db.Exec("ALTER TABLE provider_model_batch_eligibility ADD CONSTRAINT reject_probe CHECK (source <> 'probe') NOT VALID"); err != nil {
				t.Fatal(err)
			}
			syncCatalog(2)
			checkAzureCatalog(t, db, p.ID, "")
			if _, err := db.Exec("ALTER TABLE provider_model_batch_eligibility DROP CONSTRAINT reject_probe"); err != nil {
				t.Fatal(err)
			}
			before := admissions.Load()
			syncCatalog(2)
			checkAzureCatalog(t, db, p.ID, "batch-2")
			if additional := admissions.Load() - before; additional != 4 {
				t.Fatalf("expected one retry, got %d admissions", additional)
			}
		})
	}
}

func checkAzureCatalog(t *testing.T, db *sql.DB, providerID int64, wantBatch string) {
	t.Helper()
	var endpoint, batch string
	var notices int
	err := db.QueryRow(`SELECT mp.endpoint,coalesce(e.batch_deployment,''),
            (SELECT count(*) FROM model_discovery_notifications WHERE model_id=m.id)
        FROM model_provider mp JOIN models m ON mp.model_id=m.id
        LEFT JOIN provider_model_batch_eligibility e ON e.provider_id=mp.provider_id AND e.model_id=m.id AND e.eligible
        WHERE mp.provider_id=$1 AND m.name='fixture'`, providerID).Scan(&endpoint, &batch, &notices)
	if err != nil || !strings.Contains(endpoint, "/deployments/interactive/") || notices != 1 || batch != wantBatch {
		t.Fatalf("route=%q notices=%d batch=%q want %q err=%v", endpoint, notices, batch, wantBatch, err)
	}
}

func TestFailedProbeOnlyInvalidatesContradictedTargets(t *testing.T) {
	db := catalogDatabase(t)
	_, err := db.Exec(`
       INSERT INTO models(id,name) VALUES (1,'alpha'),(2,'gone'),(3,'kept'),(4,'refused'),(5,'zulu'),(6,'gone');
       INSERT INTO model_provider(provider_id,model_id) SELECT 7,id FROM models WHERE id < 6;
       INSERT INTO provider_model_batch_eligibility(provider_id,model_id,eligible,source,batch_deployment)
          VALUES (7,2,true,'probe','old'),(7,3,true,'probe','active'),(7,4,false,'refusal',NULL),
                 (8,2,true,'probe','elsewhere'),(7,6,true,'probe','unlinked');
       ALTER TABLE provider_model_batch_eligibility ADD CONSTRAINT selective_failure
          CHECK(model_id NOT IN (2,3,4)) NOT VALID`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	approved := probeState{Eligible: true, Preferred: "active", IDs: []string{"active"}, Checked: time.Now()}
	states := map[string]probeState{
		"alpha":   approved,
		"gone":    {IDs: []string{}, Checked: time.Now()},
		"kept":    approved,
		"refused": approved,
		"zulu":    approved,
	}
	if err := saveProbes(t.Context(), tx, provider{ID: 7}, states); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var saved string
	err = db.QueryRow(`SELECT string_agg(provider_id || '/' || model_id || '=' || coalesce(batch_deployment,source), ',' ORDER BY provider_id,model_id)
        FROM provider_model_batch_eligibility`).Scan(&saved)
	if err != nil || saved != "7/1=active,7/3=active,7/4=refusal,7/5=active,7/6=unlinked,8/2=elsewhere" {
		t.Fatal(saved, err)
	}
}

func TestProbeSchemaErrorAbortsCatalogRefresh(t *testing.T) {
	useDefaultBatchProbing(t)
	db := catalogDatabase(t)
	var version, admissions atomic.Int32
	p := azureTestProvider(t, db, azureCatalogServer(t, "fixture", &version, &admissions))
	if _, err := db.Exec("ALTER TABLE provider_model_batch_eligibility DROP CONSTRAINT provider_model_batch_eligibility_pkey"); err != nil {
		t.Fatal(err)
	}
	if err := New(db, "test", func() {}).syncProvider(t.Context(), p); err == nil {
		t.Fatal("missing eligibility constraint went unnoticed")
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM model_provider").Scan(&n); err != nil || n != 0 || admissions.Load() != 4 {
		t.Fatal(n, admissions.Load(), err)
	}
}

func TestProbeInvalidationFailureAbortsCatalogRefresh(t *testing.T) {
	useDefaultBatchProbing(t)
	db := catalogDatabase(t)
	var version, admissions atomic.Int32
	p := azureTestProvider(t, db, azureCatalogServer(t, "fixture", &version, &admissions))
	service := New(db, "test", func() {})
	version.Store(1)
	if err := service.syncProvider(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	checkAzureCatalog(t, db, p.ID, "batch-1")
	if _, err := db.Exec(`
       ALTER TABLE provider_model_batch_eligibility ADD CONSTRAINT reject_probe CHECK (source <> 'probe') NOT VALID;
       CREATE TABLE pinned_result(provider_id int, model_id int,
           FOREIGN KEY(provider_id,model_id) REFERENCES provider_model_batch_eligibility(provider_id,model_id));
       INSERT INTO pinned_result SELECT provider_id,model_id FROM provider_model_batch_eligibility;
       UPDATE model_provider SET endpoint='unchanged'`); err != nil {
		t.Fatal(err)
	}
	version.Store(2)
	if err := service.syncProvider(t.Context(), p); err == nil {
		t.Fatal("failed invalidation went unnoticed")
	}
	var endpoint string
	if err := db.QueryRow("SELECT endpoint FROM model_provider WHERE provider_id=$1", p.ID).Scan(&endpoint); err != nil || endpoint != "unchanged" || admissions.Load() != 8 {
		t.Fatal(endpoint, admissions.Load(), err)
	}
}
