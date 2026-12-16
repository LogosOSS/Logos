package inference

import (
	"testing"

	"logos.local/orchestrator/internal/testdb"
)

func TestRecoveryKeepsLiveReplicaAndGatewayRows(t *testing.T) {
	db, dsn := testdb.Open(t)
	_, err := db.Exec(`CREATE TABLE providers(provider_type text); CREATE TABLE log_entry(
  request_id text, result_status text,timestamp_response timestamptz, timestamp_request timestamptz default now(),
  timeout_s int, error_message text,orchestrator_owner bigint)`)
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *RequestOwner {
		o, err := ClaimRequestOwner(t.Context(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	live, ended := claim(), claim()
	defer live.Close()
	_, err = db.Exec(`INSERT INTO log_entry(request_id,orchestrator_owner,timestamp_request) VALUES
 ('live',$1,now()),('crashed',$2,now()),('gw-untouched',NULL,now()-interval '2 days'),
 ('legacy-expired',NULL,now()-interval '2 days'),('legacy-current',NULL,now())`, live.ID, ended.ID)
	ended.Close()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := live.Recover(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	var got string
	if err := db.QueryRow("SELECT string_agg(request_id,',' ORDER BY request_id) FROM log_entry WHERE result_status='error' AND timestamp_response IS NOT NULL").Scan(&got); err != nil || got != "crashed,legacy-expired" {
		t.Fatal(got, err)
	}
	if _, err := db.Exec("INSERT INTO providers VALUES ('ollama')"); err != nil {
		t.Fatal(err)
	}
	if o, err := ClaimRequestOwner(t.Context(), dsn); err == nil {
		o.Close()
		t.Fatal("admitted a dropped provider type")
	}
}
