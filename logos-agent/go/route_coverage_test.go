package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Route selection is checked without a principal. A supported protected
// operation must reach its authentication check, and none may run anonymously.
func TestMigrationRoutes(t *testing.T) {
	file := os.Getenv("LOGOS_AGENT_ROUTING_CONTRACT")
	if file == "" {
		t.Skip("use benchmarks/agent_worker_api/route_coverage.py")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Routes map[string][]string
		RPC    []string
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.Routes) == 0 || len(spec.RPC) == 0 {
		t.Fatal("empty Python route/RPC catalogue")
	}
	api := setup(t, fixtureStore{}, "/unused")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "false")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "false")
	params := regexp.MustCompile(`\{[^}]+\}`)
	var missing, unimplemented []string
	total := 0
	for template, methods := range spec.Routes {
		path := strings.NewReplacer("{mode}", "local", "{operation}", "get_controls", "{path}", "messages").Replace(template)
		path = params.ReplaceAllString(path, "1")
		for _, method := range methods {
			total++
			r := httptest.NewRequest(method, path, nil)
			if method == "POST" {
				r.Header.Set("Content-Length", "0")
			}
			w := httptest.NewRecorder()
			api.ServeHTTP(w, r)
			switch w.Code {
			case 404, 405:
				missing = append(missing, method+" "+template)
			case 401:
			case 200:
				if path != "/health" {
					t.Fatalf("unprotected route: %s %s", method, path)
				}
			default:
				t.Fatalf("%s %s returned %d before authentication", method, path, w.Code)
			}
		}
	}
	for _, op := range spec.RPC {
		if op != "egress_grant" && op != "next_queued_session" && workerReads[op].query == "" && !recoveryReads[op] && !receiptOperations[op] {
			unimplemented = append(unimplemented, op)
		}
	}
	slices.Sort(missing)
	slices.Sort(unimplemented)
	t.Logf("HTTP %d/%d, RPC %d/%d", total-len(missing), total, len(spec.RPC)-len(unimplemented), len(spec.RPC))
	for _, r := range missing {
		t.Logf("remaining HTTP: %s", r)
	}
	for _, op := range unimplemented {
		t.Logf("remaining RPC: %s", op)
	}
	if len(missing) > 0 || len(unimplemented) > 0 {
		t.Fatal("the native Agent Core is missing Python routes or worker operations")
	}

}
