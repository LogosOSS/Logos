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
	if _, err := db.ExecContext(ctx, `CREATE TABLE providers AS SELECT * FROM public.providers;
 CREATE TABLE provider_batch_capability (LIKE public.provider_batch_capability INCLUDING ALL);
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
 CHECK (CASE WHEN provider_id<>501 AND upstream_id IN ('masked-file','masked-batch','masked-result') THEN false
 WHEN upstream_id IN ('loose-file','loose-batch')
 THEN nextval('ownership_attempts')<0 ELSE true END)`); err != nil {
		t.Fatal(err)
	}
	buf, media, err := batchMultipart(upload)
	if err != nil {
		t.Fatal(err)
	}
	var providerBase string
	if err := db.QueryRowContext(ctx, "SELECT base_url FROM providers WHERE id=$1", k.id).Scan(&providerBase); err != nil {
		t.Fatal(err)
	}
	var calls []string
	var uploadID string
	batchID := "loose-batch"
	g.client.Transport = relayRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme+"://"+req.URL.Host != providerBase {
			t.Fatal("request sent to a different provider")
		}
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
			body = fmt.Sprintf(`{"id":%q,"status":"validating"}`, batchID)
		case "DELETE /v1/files/owned-input":
			status = http.StatusInternalServerError
		case "DELETE /v1/files/loose-file", "POST /v1/batches/loose-batch/cancel",
			"DELETE /v1/files/public-alias", "DELETE /v1/files/local-file", "POST /v1/batches/local-batch/cancel":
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
	// A failed INSERT can hide an ownership conflict before ON CONFLICT runs.
	// The real remote ID of a result can differ from its public ID.
	for _, tc := range []struct {
		name, kind, execution, publicID, remoteID, minted string
		shared, cleanup                                   bool
	}{
		{"shared provider storage", "file", "provider", "shared-file", "", "shared-file", true, false},
		{"unknown provider storage", "file", "provider", "unknown-file", "", "unknown-file", false, false},
		{"shared file hidden by insert error", "file", "provider", "masked-file", "", "masked-file", true, false},
		{"unknown batch hidden by insert error", "batch", "provider", "masked-batch", "", "masked-batch", false, false},
		{"provider result hidden by insert error", "file", "provider", "result-alias", "masked-result", "masked-result", true, false},
		{"distinct provider object under public alias", "file", "provider", "public-alias", "other-file", "public-alias", false, true},
		{"local file", "file", "logos", "local-file", "", "local-file", false, true},
		{"local batch", "batch", "logos", "local-batch", "", "local-batch", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := db.ExecContext(ctx, `UPDATE providers SET base_url=CASE WHEN $1 THEN (SELECT base_url FROM providers WHERE id=$2)
				 ELSE 'https://other.invalid' END WHERE id=501`, tc.shared, k.id)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("original provider rows=%d err=%v", n, err)
			}
			_, err = db.ExecContext(ctx, `INSERT INTO batch_objects(kind,execution,upstream_id,provider_object_id,provider_id,team_id)
				VALUES($1,$2,$3,nullif($4,''),CASE WHEN $2='provider' THEN 501 END,501)`, tc.kind, tc.execution, tc.publicID, tc.remoteID)
			if err != nil {
				t.Fatal(err)
			}
			calls = nil
			var want []string
			if tc.kind == "file" {
				uploadID = tc.minted
				ask(t, "POST", "files", media, buf, 502)
				want = []string{"POST /v1/files"}
				if tc.cleanup {
					want = append(want, "DELETE /v1/files/"+tc.minted)
				}
			} else {
				batchID = tc.minted
				t.Cleanup(func() { batchID = "loose-batch" })
				ask(t, "POST", "batches", "application/json", []byte(`{"input_file_id":"owned-input","endpoint":"/v1/chat/completions","completion_window":"24h"}`), 502)
				want = []string{"GET /v1/files/owned-input/content", "POST /v1/batches"}
				if tc.cleanup {
					want = append(want, "POST /v1/batches/"+tc.minted+"/cancel")
				}
			}
			if !slices.Equal(calls, want) {
				t.Errorf("provider calls %v, want %v", calls, want)
			}
			saved, err := g.ownedBatch(ctx, gatewayKey{team: 501}, tc.kind, tc.publicID)
			if err != nil || saved.execution != tc.execution || saved.providerObject != tc.remoteID || tc.execution == "provider" && saved.provider != 501 {
				t.Errorf("collision changed previous ownership: %v", err)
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

	t.Run("unreadable ownership skips cleanup", func(t *testing.T) {
		// In this private schema neither the INSERT nor the safety check can
		// resolve the remote ID. Do not send a speculative DELETE.
		if _, err := db.ExecContext(ctx, "ALTER TABLE batch_objects RENAME COLUMN provider_object_id TO unavailable"); err != nil {
			t.Fatal(err)
		}
		calls = nil
		uploadID = "owned-input"
		ask(t, "POST", "files", media, buf, 502)
		if !slices.Equal(calls, []string{"POST /v1/files"}) {
			t.Errorf("provider calls %v", calls)
		}
	})
}
