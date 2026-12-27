package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAzureProbeAdmitsEachChargeAndCleansUp(t *testing.T) {
	for _, test := range []struct {
		name    string
		deny    int
		invalid bool
		result  verdict
		calls   []string
	}{
		{"denied-upload", 1, false, unknown, []string{"admit"}},
		{"denied-create", 2, false, unknown, []string{"admit", "POST files", "admit", "DELETE files/file-a"}},
		{"rejected", 0, true, rejected, []string{"admit", "POST files", "admit", "POST batches", "DELETE files/file-a"}},
		{"accepted", 0, false, accepted, []string{"admit", "POST files", "admit", "POST batches", "POST batches/batch-a/cancel", "DELETE files/file-a"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			admissions := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.URL.Path == "/internal/provider-spend/status" {
					calls = append(calls, "admit")
					admissions++
					if r.URL.Query().Get("provider_id") != "7" || r.Header.Get("Authorization") != "Bearer test" {
						t.Error("wrong admission")
					}
					if admissions == test.deny {
						w.WriteHeader(402)
					} else {
						w.WriteHeader(204)
					}
					return
				}
				path := strings.TrimPrefix(r.URL.Path, "/openai/v1/")
				calls = append(calls, r.Method+" "+path)
				if r.Header.Get("Api-Key") != "fixture" {
					t.Error("wrong provider credential")
				}
				switch path {
				case "files":
					f, _, err := r.FormFile("file")
					if err != nil {
						t.Error(err)
						return
					}
					defer f.Close()
					b, err := io.ReadAll(f)
					if err != nil || !strings.Contains(string(b), `"model":"deployment-a"`) || r.FormValue("purpose") != "batch" {
						t.Error("wrong input")
					}
					fmt.Fprint(w, `{"id":"file-a"}`)
				case "batches":
					if test.invalid {
						w.WriteHeader(400)
						fmt.Fprint(w, `{"error":{"code":"invalid_deployment_type"}}`)
					} else {
						fmt.Fprint(w, `{"id":"batch-a"}`)
					}
				default:
					w.WriteHeader(204)
				}
			}))
			defer server.Close()
			t.Setenv("LOGOS_INFERENCE_GATEWAY_URL", server.URL)
			s := New(nil, "test", nil)
			v, _ := s.probeDeployment(t.Context(), provider{ID: 7, URL: server.URL, Key: "fixture"}, "deployment-a", "chat/completions")
			mu.Lock()
			defer mu.Unlock()
			if v != test.result || !slices.Equal(calls, test.calls) {
				t.Fatal(v, calls)
			}
		})
	}
}
func TestProbeExpiresChangedAndRemovedDeployments(t *testing.T) {
	now := time.Now()
	p := probeState{Source: "probe", Eligible: true, Checked: now, IDs: []string{"prior"}}
	if p.due([]deployment{{ID: "prior"}}, now, time.Hour) || !p.due([]deployment{{ID: "other"}}, now, time.Hour) || !p.due([]deployment{{ID: "prior", Updated: float64(now.Add(time.Minute).Unix())}}, now, time.Hour) || !p.due([]deployment{{ID: "prior"}}, now.Add(time.Hour), time.Hour) {
		t.Fatal(p)
	}
	if !reflect.DeepEqual(probeInput("id", "audio/speech"), []byte(nil)) {
		t.Fatal("unsupported operation probed")
	}
}

type imageProbeTransport struct {
	t        *testing.T
	stage    string
	code     int
	response string
	calls    []string
}

func (f *imageProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	call := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/openai/v1/")
	f.calls = append(f.calls, call)
	code, body := 200, ""
	switch call {
	case "GET /internal/provider-spend/status":
		code = 204
	case "POST files":
		file, _, err := r.FormFile("file")
		if err != nil {
			f.t.Fatal(err)
		}
		defer file.Close()
		var line struct {
			URL  string
			Body map[string]any
		}
		dec := json.NewDecoder(file)
		if dec.Decode(&line) != nil || dec.Decode(new(any)) != io.EOF || line.URL != "/images/generations" || len(line.Body) != 1 || line.Body["model"] != "candidate" {
			f.t.Fatalf("expected one prompt-free image probe, got %+v", line)
		}
		body = `{"id":"file-a"}`
	case "POST batches":
		var request struct{ Endpoint string }
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.Endpoint != "/images/generations" {
			f.t.Fatal(request)
		}
		body = `{"id":"batch-a","status":"validating"}`
	case "GET batches/batch-a":
		if r.Header.Get("Api-Key") != "fixture" {
			f.t.Fatal("status request lost provider credentials")
		}
	case "POST batches/batch-a/cancel", "DELETE files/file-a":
		code = 204
	default:
		f.t.Fatal("unexpected call", call)
	}
	if call == f.stage {
		if f.code == 0 {
			return nil, context.DeadlineExceeded
		}
		code, body = f.code, f.response
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
}

func TestImageBatchProbeChecksValidationOnceBeforeCleanup(t *testing.T) {
	t.Setenv("LOGOS_INFERENCE_GATEWAY_URL", "https://gateway.invalid")
	t.Setenv("LOGOS_AZURE_BATCH_API_VERSION", "")
	const upload = "POST files"
	const create = "POST batches"
	const poll = "GET batches/batch-a"
	const admit = "GET /internal/provider-spend/status"
	for _, tc := range []struct {
		name, stage string
		code        int
		body        string
		want        verdict
	}{
		{"accepted", poll, 200, `{"id":"batch-a","status":"in_progress"}`, accepted},
		{"completed", poll, 200, `{"id":"batch-a","status":"completed","request_counts":{"failed":0}}`, accepted},
		{"already-finalizing", create, 200, `{"id":"batch-a","status":"finalizing"}`, accepted},
		{"pending", poll, 200, `{"id":"batch-a","status":"validating"}`, unknown},
		{"unsupported", poll, 200, `{"id":"batch-a","status":"failed","errors":{"data":[{"code":"unsupported_endpoint"}]}}`, rejected},
		{"required", poll, 200, `{"id":"batch-a","status":"failed","error":{"message":"A prompt is required."}}`, unknown},
		{"failed-count", poll, 200, `{"id":"batch-a","status":"completed","request_counts":{"failed":1}}`, unknown},
		{"errors", poll, 200, `{"id":"batch-a","status":"completed","errors":["invalid prompt"]}`, unknown},
		{"timeout", poll, 0, "", unknown},
		{"malformed", poll, 200, `{"id":"batch-a","status":"completed"}extra`, unknown},
		{"upload-refused", upload, 400, `{"error":{"code":"unsupported_endpoint"}}`, rejected},
		{"sku", create, 400, `{"errors":{"data":[{"code":"invalid_deployment_type"}]}}`, rejected},
		{"endpoint", create, 422, `{"error":{"code":"unsupported_batch_endpoint"}}`, rejected},
		{"unsupported-message", create, 400, `{"error":{"message":"Endpoint /images/generations is not supported."}}`, rejected},
		{"versioned", create, 400, `{"error":{"message":"The endpoint '/v1/images/generations' is not supported."}}`, rejected},
		{"size", create, 400, `{"error":{"message":"Size is not supported for /images/generations."}}`, unknown},
		{"batch-size", create, 400, `{"error":{"message":"Size is not supported for /images/generations in batch mode."}}`, unknown},
		{"quality", create, 400, `{"error":{"message":"Endpoint /images/generations: quality is not supported."}}`, unknown},
		{"prompt", create, 400, `{"error":{"message":"A prompt is required."}}`, unknown},
		{"quota", create, 429, `{"error":{"message":"Quota exceeded."}}`, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &imageProbeTransport{t: t, stage: tc.stage, code: tc.code, response: tc.body}
			s := New(nil, "test", nil)
			s.client.Transport = transport
			p := provider{ID: 7, URL: "https://provider.invalid", Key: "fixture"}
			got, _ := s.probeDeployment(t.Context(), p, "candidate", imageOperation)
			want := []string{admit, upload}
			if tc.stage != upload {
				want = append(want, admit, create)
				if tc.stage == poll {
					want = append(want, poll)
				}
				if tc.stage == poll || tc.code == 200 {
					want = append(want, "POST batches/batch-a/cancel")
				}
				want = append(want, "DELETE files/file-a")
			}
			if got != tc.want || !slices.Equal(transport.calls, want) {
				t.Fatalf("got %v %v, want %v %v", got, transport.calls, tc.want, want)
			}
		})
	}
}

func TestLocalExclusionExpiresOnlyForImages(t *testing.T) {
	now := time.Now()
	p := probeState{Source: "probe", Checked: now, Detail: "unsupported operation"}
	if !p.due([]deployment{{Model: "sample-image"}}, now, time.Hour) || p.due([]deployment{{Model: "sample-transcribe"}}, now, time.Hour) {
		t.Fatal("only image exclusions should be retried before expiry")
	}
}
