package inferencejobs

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

func TestPollingErrorPreservesProviderDetailsAndBoundsPlainText(t *testing.T) {
	for _, test := range []struct {
		input                           any
		code, want                      int
		kind, description, providerCode string
	}{
		{map[string]any{"error": map[string]any{"type": "provider_error", "message": "incorrect field", "code": "invalid_model", "param": "model"}}, 422, 422, "provider_error", "incorrect field", "invalid_model"},
		{map[string]any{"error": "context length exceeded by input"}, 500, 400, "invalid_request_error", "context length exceeded by input", "context_length_exceeded"},
		{nil, 429, 429, "rate_limit_error", "Upstream returned HTTP 429", ""},
		{strings.Repeat("ø", 501), 504, 504, "timeout_error", strings.Repeat("ø", 497) + "...", ""},
		{"unavailable", 401, 401, "authentication_error", "unavailable", ""},
		{"unavailable", 403, 403, "permission_error", "unavailable", ""},
		{"unavailable", 409, 409, "conflict_error", "unavailable", ""},
		{[]any{"err", 1}, 503, 503, "api_error", `["err",1]`, ""},
	} {
		code, out := protocols.NormalizeError(test.code, test.input)
		detail := out.(map[string]any)["error"].(map[string]any)
		if code != test.want || detail["message"] != test.description || detail["type"] != test.kind || test.providerCode != "" && detail["code"] != test.providerCode {
			t.Error(test.code, code, detail)
		}
		if test.providerCode == "invalid_model" && detail["param"] != "model" {
			t.Fatal(detail)
		}
	}
}

func TestOwnerRenewsOnlyItsLiveRows(t *testing.T) {
	db := jobsDB(t)
	a := New(db, nil, nil, nil, nil, nil, nil)
	var live, abandoned int64
	for _, id := range []*int64{&live, &abandoned} {
		if err := db.QueryRow(`INSERT INTO jobs(status,request_payload,updated_at) VALUES('running',jsonb_build_object('executor',$1::text,'orchestrator_owner',$2::text),now()-interval '10 minutes') RETURNING id`, native, a.installation).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.maintain(t.Context(), map[int64]bool{live: true}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]string{live: "running", abandoned: "failed"} {
		var status string
		if err := db.QueryRow("SELECT status FROM jobs WHERE id=$1", id).Scan(&status); err != nil || status != want {
			t.Error(id, status, want, err)
		}
	}
}

func TestInvalidWorkerResponseSettlesWithoutRetryingExecution(t *testing.T) {
	keys := newKeys()
	doc := snapshot{Executor: native, Path: "v1/score", Body: map[string]any{}, KeyID: 1, Team: keys.owner().Team}
	b, _ := json.Marshal(doc)
	job := work{team: sql.NullInt64{Int64: 20, Valid: true}, key: sql.NullInt64{Int64: 1, Valid: true}, payload: b}
	for _, tc := range []struct {
		write executeFunc
		want  string
	}{
		{func(http.ResponseWriter, *http.Request, identity.Caller) { panic("private upstream failure") }, "Local inference job interrupted"},
		{func(w http.ResponseWriter, _ *http.Request, _ identity.Caller) { w.Write([]byte("not json")) }, "Invalid local inference response"},
	} {
		api := New(nil, nil, keys, nil, tc.write, nil, nil)
		result, failure := api.dispatch(t.Context(), job)
		if result != nil || failure != tc.want {
			t.Fatal(result, failure)
		}
	}
	writer := &resultWriter{header: make(http.Header)}
	writer.WriteHeader(201)
	writer.WriteHeader(202)
	if n, err := writer.Write(bytes.Repeat([]byte{0}, maxBody+1)); err == nil || n != 0 || !writer.overflow || writer.body.Len() != 0 || writer.code != 201 {
		t.Fatal(n, err, writer.code, writer.body.Len())
	}
}
