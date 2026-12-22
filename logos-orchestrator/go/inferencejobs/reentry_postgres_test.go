package inferencejobs

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"logos.local/orchestrator/identity"
)

// A suspended queue can contain both requests with no owner information and
// native requests that have never been dispatched. Age alone cannot tell them apart.
func TestResumingMixedQueueRevalidatesPendingOwner(t *testing.T) {
	for _, tc := range []struct {
		name       string
		team       int32
		wantStatus string
		wantCalls  int
	}{
		{"unchanged owner", 20, "success", 1},
		{"key moved to another team", 21, "failed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := jobsDB(t)
			keys := newKeys()
			auth := &identity.Public{Store: keys}
			const legacy = `{"path":"v1/chat/completions","method":"POST","body":{"model":"local"},"headers":{},"client_ip":"127.0.0.1","api_key_id":1,"team_id":20,"user_id":null,"environment":"test"}`
			if _, err := db.Exec(`INSERT INTO jobs(status,request_payload,api_key_id,team_id,environment)
                 VALUES ('pending',$1::jsonb,1,20,'test'), ('running',$1::jsonb,1,20,'test')`, legacy); err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			New(db, auth, keys, localTarget, nil, nil, nil).Routes(mux)
			submitted := request(mux, "POST", "/jobs/v1/chat/completions", "fixture-private", `{"model":"local","messages":[]}`)
			var receipt struct {
				ID int64 `json:"job_id"`
			}
			if err := json.Unmarshal(submitted.Body.Bytes(), &receipt); err != nil || submitted.Code != http.StatusAccepted || receipt.ID == 0 {
				t.Fatal("submission", submitted.Code, err)
			}

			if _, err := db.Exec(`UPDATE jobs SET created_at=now()-interval '2 days',updated_at=now()-interval '2 days'`); err != nil {
				t.Fatal(err)
			}
			keys.team.Store(tc.team)
			calls := 0
			execute := func(w http.ResponseWriter, _ *http.Request, _ identity.Caller) {
				calls++
				publicJSON(w, http.StatusOK, map[string]bool{"ok": true})
			}
			resumed := New(db, auth, keys, localTarget, execute, nil, nil)
			if err := resumed.maintain(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			job, err := resumed.claim(t.Context())
			if err != nil || job.id != receipt.ID {
				t.Fatal("claimed the wrong job", job.id, err)
			}
			resumed.process(t.Context(), job)
			var status string
			var hasResult bool
			if err := db.QueryRow(`SELECT status,result_payload IS NOT NULL FROM jobs WHERE id=$1`, receipt.ID).Scan(&status, &hasResult); err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus || calls != tc.wantCalls || hasResult != (tc.wantCalls == 1) {
				t.Fatal("unexpected resumed outcome", status, calls, hasResult)
			}
			if _, err := resumed.claim(t.Context()); err != sql.ErrNoRows {
				t.Fatal("unexpected second claim", err)
			}
			var intact bool
			err = db.QueryRow(`SELECT array_agg(status::text ORDER BY id)=ARRAY['pending','running']
                AND bool_and(updated_at=created_at AND request_payload=$1::jsonb)
                FROM jobs WHERE id<>$2`, legacy, receipt.ID).Scan(&intact)
			if err != nil || !intact {
				t.Fatal("changed a legacy job", err)
			}
		})
	}
}
