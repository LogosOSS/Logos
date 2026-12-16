package discovery

import (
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
