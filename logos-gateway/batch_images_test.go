package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImageBatchRefusals(t *testing.T) {
	for _, response := range []string{
		`{"error":{"code":"unsupported_batch_endpoint"}}`,
		`{"errors":{"data":[{"code":"unsupported_endpoint"}]}}`,
		`{"error":{"message":"Endpoint /images/generations is not supported."}}`,
		`{"errors":{"data":[{"message":"Line 1 failed."},{"message":"The endpoint '/v1/images/generations' is not supported."}]}}`,
	} {
		if refusalReason(parseObject([]byte(response))) == "" {
			t.Errorf("missed image endpoint rejection: %s", response)
		}
	}
	for _, response := range []string{
		`{"error":{"code":"invalid_request_error","message":"Missing prompt"}}`,
		`{"error":{"message":"Size is not supported for /images/generations."}}`,
		`{"error":{"message":"Size is not supported for /images/generations in batch mode."}}`,
		`{"error":{"message":"Endpoint /images/generations: quality is not supported."}}`,
	} {
		if refusalReason(parseObject([]byte(response))) != "" {
			t.Errorf("invalid input must not invalidate provider eligibility: %s", response)
		}
	}
}

func TestDirectImageBatchInput(t *testing.T) {
	input := []byte(`{"custom_id":"one","method":"POST","url":"/v1/images/generations","body":{"model":"sample-image","prompt":"A lighthouse"}}`)
	names, err := inspectBatchLines(input, nil)
	if err != nil || len(names) != 1 || names[0] != "sample-image" {
		t.Fatalf("image-only grants: %v %v", names, err)
	}
	if permitBatch(names, map[string]batchModel{"text": {name: "text"}}) == nil {
		t.Fatal("missing image grant accepted")
	}
	for _, op := range []string{"images/edits", "images/variations", "images/generations/extra"} {
		if _, err := inspectBatchLines(bytes.ReplaceAll(input, []byte("images/generations"), []byte(op)), nil); err == nil {
			t.Errorf("accepted unsupported operation %s", op)
		}
	}
	catalog := map[string]batchModel{"sample-image": {name: "sample-image", azureName: "image-batch"}}
	for _, azure := range []bool{false, true} {
		raw, err := rewriteBatch(input, catalog, azure)
		if err != nil {
			t.Fatal(err)
		}
		line := parseObject(raw)
		body := parseObject(line["body"])
		path, model := "/v1/images/generations", "sample-image"
		if azure {
			path, model = "/images/generations", "image-batch"
		}
		if batchText(line["url"]) != path || batchText(body["model"]) != model || batchText(body["prompt"]) != "A lighthouse" {
			t.Fatalf("bad rewrite: %s", raw)
		}
	}
}

// Use the existing single-model admin fixture. The image job never needs a chat grant.
func checkDirectImageBatches(t *testing.T, g *Gateway, key gatewayKey, policy admissionPolicy) {
	ctx := t.Context()
	t.Setenv("LOGOS_AZURE_BATCH_API_VERSION", "")
	const imagePath = "/v1/images/generations"
	const line = `{"custom_id":"coast","method":"POST","url":"/v1/images/generations","body":{"model":"ci-model","prompt":"A lighthouse"}}`
	const deployed = `{"custom_id":"coast","method":"POST","url":"/images/generations","body":{"model":"batch-image","prompt":"A lighthouse"}}`
	var rejectUpload atomic.Bool
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("api-key") != "synthetic-batch-secret" {
			t.Error("expected Azure authentication")
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /openai/v1/batches":
			fmt.Fprint(w, `{"data":[]}`)
		case "POST /openai/v1/files":
			if rejectUpload.Load() {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":{"message":"Endpoint /images/generations is not supported."}}`)
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer f.Close()
			data, _ := io.ReadAll(f)
			row := parseObject(data)
			if batchText(row["url"]) != "/images/generations" || batchText(parseObject(row["body"])["model"]) != "batch-image" {
				t.Errorf("wrong deployment or endpoint: %s", data)
			}
			fmt.Fprint(w, `{"id":"image-input"}`)
		case "GET /openai/v1/files/image-input/content":
			fmt.Fprintln(w, deployed)
		case "POST /openai/v1/batches":
			var req struct{ Endpoint string }
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Endpoint != "/images/generations" {
				t.Errorf("wrong batch endpoint: %s", req.Endpoint)
			}
			fmt.Fprint(w, `{"id":"image-batch","status":"validating"}`)
		default:
			t.Errorf("unexpected provider path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer provider.Close()
	old := g.client
	g.client = *provider.Client()
	defer func() { g.client = old }()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := g.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE providers SET cloud_provider_type='azure',base_url=$2 WHERE id=$1", key.id, provider.URL)
	exec("DELETE FROM provider_model_batch_eligibility WHERE provider_id=$1", key.id)
	ask := func(k gatewayKey, method, path, mode, media string, body []byte, code int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Header.Set("X-Logos-Batch-Execution", mode)
		r.Header.Set("Content-Type", media)
		w := httptest.NewRecorder()
		if !g.serveBatch(w, r, k, policy, time.Now()) || w.Code != code {
			t.Fatalf("%s %s: got %d expected %d, %.300s", method, path, w.Code, code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	raw, media, err := batchMultipart(&batchUpload{filename: "images.jsonl", content: []byte(line)})
	if err != nil {
		t.Fatal(err)
	}
	upload := func(mode string, code int) object {
		return parseObject(ask(key, "POST", "/v1/files", mode, media, raw, code))
	}
	create := func(file, endpoint, mode string, code int) object {
		body := []byte(fmt.Sprintf(`{"input_file_id":%q,"endpoint":%q,"completion_window":"24h"}`, file, endpoint))
		return parseObject(ask(key, "POST", "/v1/batches", mode, "application/json", body, code))
	}
	if e := upload("provider", 400); batchText(parseObject(e["error"])["code"]) != "model_not_available_for_batch" {
		t.Fatal(e)
	}
	// Reverse lexical order to distinguish the input order from an ID sort.
	ordered := line + "\n" + strings.Replace(line, "coast", "bay", 1)
	localRaw, localMedia, err := batchMultipart(&batchUpload{filename: "images.jsonl", content: []byte(ordered)})
	if err != nil {
		t.Fatal(err)
	}
	f := parseObject(ask(key, "POST", "/v1/files", "auto", localMedia, localRaw, 200))
	if batchText(f["logos_execution"]) != "logos" {
		t.Fatal("unconfirmed image batch went upstream")
	}
	input := batchText(f["id"])
	create(input, imagePath, "provider", 400)
	create(input, "/v1/responses", "auto", 400)
	local := create(input, imagePath, "auto", 200)
	lease, err := g.claimQueue(ctx, 120)
	if err != nil || lease.publicID != batchText(local["id"]) {
		t.Fatalf("lease: %v", err)
	}
	image := strings.Repeat("A", jsonCaptureLimit+4)
	dispatch := func(_ context.Context, id int, path string, _ http.Header, body []byte) (int, []byte, http.Header) {
		if id != key.id || path != imagePath || batchText(parseObject(body)["model"]) != "ci-model" {
			t.Errorf("wrong dispatch %d %s %s", id, path, body)
		}
		return 200, []byte(`{"data":[{"b64_json":"` + image + `"}]}`), nil
	}
	if err := g.runQueue(ctx, lease, 120, make(chan struct{}, 1), dispatch); err != nil {
		t.Fatal(err)
	}
	job := parseObject(ask(key, "GET", "/v1/batches/"+lease.publicID, "", "", nil, 200))
	output := "/v1/files/" + batchText(job["output_file_id"])
	ask(key, "DELETE", "/v1/files/"+input, "", "", nil, 200)
	foreign := key
	foreign.team++
	ask(foreign, "GET", output+"/content", "", "", nil, 404)
	details := parseObject(ask(key, "GET", output, "", "", nil, 200))
	result := ask(key, "GET", output+"/content", "", "", nil, 200)
	rows := bytes.Split(bytes.TrimSpace(result), []byte("\n"))
	if len(rows) != 2 || batchText(parseObject(rows[0])["custom_id"]) != "coast" || batchText(parseObject(rows[1])["custom_id"]) != "bay" {
		t.Fatal("image output lost the input order")
	}
	if !bytes.Contains(rows[0], []byte(image)) || !bytes.Contains(rows[1], []byte(image)) || string(details["bytes"]) != strconv.Itoa(len(result)) {
		t.Fatalf("wrong result, got %d bytes", len(result))
	}
	ask(key, "DELETE", output, "", "", nil, 200)
	ask(key, "GET", output+"/content", "", "", nil, 404)
	exec(`INSERT INTO provider_model_batch_eligibility(provider_id,model_id,eligible,batch_deployment,source) VALUES($1,$1,true,'batch-image','probe')`, key.id)
	file := upload("auto", 200)
	if batchText(file["logos_execution"]) != "provider" {
		t.Fatal("confirmed image batch not forwarded")
	}
	create("image-input", "/v1/responses", "auto", 400)
	if b := create("image-input", imagePath, "provider", 200); batchText(b["logos_execution"]) != "provider" {
		t.Fatal(b)
	}
	var snapshot string
	if err := g.db.QueryRowContext(ctx, "SELECT request_metadata::text FROM batch_objects WHERE upstream_id='image-batch'").Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(snapshot, "lighthouse") || !strings.Contains(snapshot, "batch-image") {
		t.Fatal("missing or overbroad provider billing metadata")
	}
	rejectUpload.Store(true)
	fallback := upload("auto", 200)
	if batchText(fallback["logos_execution"]) != "logos" {
		t.Fatal("expected a local file after an explicit image endpoint refusal")
	}
	got := ask(key, "GET", "/v1/files/"+batchText(fallback["id"])+"/content", "", "", nil, 200)
	if batchText(parseObject(parseObject(got)["body"])["model"]) != "ci-model" {
		t.Fatal("fallback retained the provider deployment")
	}
	if e := upload("provider", 400); batchText(parseObject(e["error"])["code"]) != "model_not_available_for_batch" {
		t.Fatal("forced provider execution must fail after the endpoint refusal")
	}
}
