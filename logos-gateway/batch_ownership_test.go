package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// Reuse the authorized provider from the integration fixture. Keep object
// ownership and the injected failure in this test's private schema.
func checkBatchOwnershipFailures(t *testing.T, k gatewayKey, policy admissionPolicy, upload *batchUpload) {
	ctx := t.Context()
	db := queueTestDatabase(t)
	// Isolate the capability cache and model refusals from other subtests.
	// An unrelated refusal would route an automatic upload to the local queue.
	if _, err := db.ExecContext(ctx, `CREATE TABLE provider_batch_capability (LIKE public.provider_batch_capability INCLUDING ALL);
 CREATE TABLE provider_model_batch_eligibility (LIKE public.provider_model_batch_eligibility INCLUDING ALL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_batch_capability(provider_id,supports_batch,detail,checked_at)
 VALUES($1,true,'fixture',now())`, k.id); err != nil {
		t.Fatal(err)
	}
	g := Gateway{db: db, admission: newAdmission(db, "")}
	g.admission.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute)})
	file := batchOwner{kind: "file", key: k.id, team: k.team, user: k.user, provider: k.id, upstream: "owned-input"}
	if err := g.registerMinted(ctx, file, "processed"); err != nil {
		t.Fatal(err)
	}
	// Sequence increments survive a rejected INSERT. Count each real attempt
	// even when the failing statement is rolled back.
	if _, err := db.ExecContext(ctx, `CREATE SEQUENCE ownership_attempts;
 ALTER TABLE batch_objects ADD CONSTRAINT refuse_unrecordable_objects
 CHECK (CASE WHEN upstream_id IN ('loose-file','loose-batch')
 THEN nextval('ownership_attempts')<0 ELSE true END)`); err != nil {
		t.Fatal(err)
	}
	buf, media, err := batchMultipart(upload)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	var uploadID string
	g.client.Transport = relayRoundTripper(func(req *http.Request) (*http.Response, error) {
		route := req.Method + " " + req.URL.Path
		calls = append(calls, route)
		status := http.StatusOK
		var body string
		switch route {
		case "POST /v1/files":
			body = fmt.Sprintf(`{"id":%q,"object":"file"}`, uploadID)
		case "GET /v1/files/owned-input/content":
			body = string(upload.content)
		case "POST /v1/batches":
			body = `{"id":"loose-batch","status":"validating"}`
		case "DELETE /v1/files/owned-input":
			status = http.StatusInternalServerError
		case "DELETE /v1/files/loose-file", "POST /v1/batches/loose-batch/cancel":
			body = "{}"
		default:
			return nil, fmt.Errorf("unexpected operation %s", route)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	ask := func(t *testing.T, method, path, contentType string, body []byte, want int) object {
		t.Helper()
		r := httptest.NewRequest(method, "/v1/"+path, bytes.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		if !g.serveBatch(w, r, k, policy, time.Now()) || w.Code != want {
			t.Fatalf("%s %s returned %d, want %d, provider calls %v", method, path, w.Code, want, calls)
		}
		reply := parseObject(w.Body.Bytes())
		if want == 502 && batchText(parseObject(reply["error"])["code"]) != "batch_ownership_unrecorded" {
			t.Error("wrong ownership error")
		}
		return reply
	}
	t.Run("failed delete retains ownership", func(t *testing.T) {
		calls = nil
		ask(t, "DELETE", "files/owned-input", "", nil, 500)
		list := ask(t, "GET", "files", "", nil, 200)
		if !bytes.Contains(list["data"], []byte(`"owned-input"`)) || !slices.Equal(calls, []string{"DELETE /v1/files/owned-input"}) {
			t.Errorf("failed deletion lost the file or recontacted the provider: %v", calls)
		}
	})
	// Two provider records may share a remote object. Refuse the new
	// registration without deleting it, including for the same key.
	for _, original := range []batchOwner{
		{kind: "file", key: k.id, team: k.team, user: k.user, provider: 501, upstream: "same-owner"},
		{kind: "file", key: 501, team: 501, user: 501, provider: 501, upstream: "other-owner"},
	} {
		t.Run("collision "+original.upstream, func(t *testing.T) {
			calls = nil
			uploadID = original.upstream
			if err := g.registerMinted(ctx, original, "processed"); err != nil {
				t.Fatal(err)
			}
			ask(t, "POST", "files", media, buf, 502)
			key := gatewayKey{id: original.key, team: original.team, user: original.user}
			saved, err := g.ownedBatch(ctx, key, "file", uploadID)
			if err != nil || saved.provider != original.provider || saved.key != original.key || saved.team != original.team || saved.user != original.user {
				t.Fatalf("collision changed the original owner: %v", err)
			}
			if original.team != k.team {
				ask(t, "GET", "files/"+uploadID, "", nil, 404)
			}
			if !slices.Equal(calls, []string{"POST /v1/files"}) {
				t.Errorf("unexpected provider calls %v", calls)
			}
		})
	}
	for _, tc := range []struct {
		path, media string
		data        []byte
		want        []string
	}{
		{"files", media, buf, []string{"POST /v1/files", "DELETE /v1/files/loose-file"}},
		{"batches", "application/json", []byte(`{"input_file_id":"owned-input","endpoint":"/v1/chat/completions","completion_window":"24h"}`), []string{"GET /v1/files/owned-input/content", "POST /v1/batches", "POST /v1/batches/loose-batch/cancel"}},
	} {
		t.Run("registration fails for "+tc.path, func(t *testing.T) {
			calls = nil
			uploadID = "loose-file"
			if _, err := db.ExecContext(ctx, "ALTER SEQUENCE ownership_attempts RESTART WITH 1"); err != nil {
				t.Fatal(err)
			}
			ask(t, "POST", tc.path, tc.media, tc.data, 502)
			if !slices.Equal(calls, tc.want) {
				t.Fatalf("provider calls %v, want %v", calls, tc.want)
			}
			var attempts int
			var preserved bool
			err := db.QueryRowContext(ctx, `SELECT last_value,
 EXISTS(SELECT FROM batch_objects WHERE upstream_id='owned-input') AND
 NOT EXISTS(SELECT FROM batch_objects WHERE upstream_id IN ('loose-file','loose-batch'))
 FROM ownership_attempts`).Scan(&attempts, &preserved)
			if err != nil || attempts != 3 || !preserved {
				t.Errorf("attempts=%d preserved=%t err=%v", attempts, preserved, err)
			}
		})
	}
}
