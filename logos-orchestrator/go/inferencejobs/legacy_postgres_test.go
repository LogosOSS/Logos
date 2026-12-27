package inferencejobs

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"logos.local/orchestrator/identity"
)

// Legacy replicas can still be serving during a rolling upgrade. Their jobs
// lack a renewable lease and must not be stolen or expired by a new replica.
func TestLegacyInferenceJobsDuringRollingUpgrade(t *testing.T) {
	db := jobsDB(t)
	keys := newKeys()
	api := New(db, &identity.Public{Store: keys}, keys, nil, nil, nil, nil)
	mux := http.NewServeMux()
	api.Routes(mux)
	const payload = `{"path":"v1/chat/completions","method":"POST","headers":{"authorization":"[REDACTED]"},"body":{"model":"demo","messages":[]},"client_ip":"127.0.0.1","api_key_id":1,"team_id":20,"user_id":null,"environment":"test"}`
	for _, tc := range []struct {
		name, status, raw, failure string
		code                       int
		expected                   string
	}{
		{"accepted", "pending", "", "", 200, ""},
		{"executing", "running", "", "", 200, ""},
		{"completed", "success", `{"status_code":200,"data":{"answer":"fixture-result"}}`, "", 200, "fixture-result"},
		{"provider error", "success", `{"status_code":429,"data":{"error":{"message":"quota"}}}`, "", 429, "quota"},
		{"interrupted", "failed", "", "Interrupted during restart", 500, "Interrupted during restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var id int
			err := db.QueryRow(`INSERT INTO jobs(status,request_payload,result_payload,error_message,created_at,updated_at,api_key_id,team_id,environment)
    VALUES($1,$2::jsonb,nullif($3,'')::jsonb,nullif($4,''),now()-interval '10 minutes',now()-interval '10 minutes',1,20,'test') RETURNING id`, tc.status, payload, tc.raw, tc.failure).Scan(&id)
			if err != nil {
				t.Fatal(err)
			}
			if err = api.maintain(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			if _, err = api.claim(t.Context()); err != sql.ErrNoRows {
				t.Fatalf("claimed unowned job: %v", err)
			}
			path := fmt.Sprintf("/jobs/%d", id)
			w := request(mux, "GET", path, "fixture-private", "")
			var body struct {
				Status        string
				Result, Error any
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.code || body.Status != tc.status || !strings.Contains(w.Body.String(), tc.expected) {
				t.Fatal(w.Code, w.Body, err)
			}
			if (tc.status == "pending" || tc.status == "running") && (body.Result != nil || body.Error != nil) {
				t.Fatal(w.Body)
			}
			denied := request(mux, "GET", path, "other", "")
			if denied.Code != 403 || tc.expected != "" && strings.Contains(denied.Body.String(), tc.expected) {
				t.Fatal("unrelated key could read job", denied.Code, denied.Body)
			}
		})
	}
}
