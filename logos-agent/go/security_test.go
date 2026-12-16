package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func (f fixtureStore) securityKey(context.Context, string) (int64, *int64, error) {
	return 0, nil, f.check
}
func (f fixtureStore) securityRequest(context.Context, securityInput) (any, error) {
	return secMap{}, f.check
}
func TestSecurityHTTPBoundaries(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "false")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "false")
	for _, row := range []struct {
		path   string
		length int64
		want   int
	}{{"/security/inventory", -1, 411}, {"/security/inventory", 8<<20 + 1, 413}, {"/security/scans/trivy", 64<<20 + 1, 413}, {"/security/scans/trivy", 64 << 20, 401}, {"/security/inventory", 2, 401}, {"/security/scans/trivy", 2, 401}} {
		r := httptest.NewRequest("POST", row.path, strings.NewReader("{}"))
		r.ContentLength = row.length
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != row.want {
			t.Errorf("%s length=%d got %d: %s", row.path, row.length, w.Code, w.Body)
		}
	}
}
func TestSecurityValidation(t *testing.T) {
	hdr := func(key string, value any) secMap {
		return secMap{"source": "fixture", "observed_at": time.Now().UTC().Format(time.RFC3339), "complete": true, "hosts": []any{secMap{"key": " A.Example ", "kind": "vm", "display_name": "a", key: value}}}
	}
	for _, m := range []secMap{hdr("groups", secMap{"a": true}), hdr("unexpected", 1), hdr("packages", nil), hdr("containers", []any{secMap{"image_id": "bad", "name": "a"}})} {
		if _, e := secValidate("inventory", m); e == nil {
			t.Fatalf("invalid input accepted %v", m)
		}
	}
	b, e := secValidate("inventory", hdr("groups", secMap{}))
	if e != nil || secDocs(b["hosts"])[0]["key"] != "a.example" {
		t.Fatalf("normalization: %v %v", b, e)
	}
}

type securityFixture struct {
	fixtureStore
	id    int64
	team  *int64
	input securityInput
}

func (f *securityFixture) securityKey(context.Context, string) (int64, *int64, error) {
	return f.id, f.team, f.check
}
func (f *securityFixture) securityRequest(_ context.Context, r securityInput) (any, error) {
	f.input = r
	return secMap{}, nil
}
func TestIntakeKeyScope(t *testing.T) {
	team := int64(32)
	f := &securityFixture{id: 17, team: &team}
	api := setup(t, f, "/unused")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "false")
	t.Setenv("LOGOS_AGENT_SECURITY_INGEST_TEAM_ID", "32")
	try := func(path string) int {
		r := httptest.NewRequest("GET", path, io.Reader(nil))
		r.Header.Set("logos-key", "fixture")
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		return w.Code
	}
	if try("/security/fleet/summary") != 200 || f.input.by != "key:17" || try("/security/fleet") != 401 {
		t.Fatal("intake scope or key audit is wrong")
	}
	team = 19
	if try("/security/fleet/summary") != 403 {
		t.Fatal("wrong team")
	}
	f.team = nil
	if try("/security/fleet/summary") != 401 {
		t.Fatal("unknown key")
	}
	f.check = fmt.Errorf("query failed")
	if try("/security/fleet/summary") != 503 {
		t.Fatal("store failure")
	}
}

func TestSecurityReportRejectsUnprovenClaims(t *testing.T) {
	sha := strings.Repeat("a", 40)
	rationale := "The synthetic package is present only in an archived manifest."
	item := secMap{"assessment_id": "7", "rating": "unconfirmed", "rationale": rationale, "recommended_action": rationale, "affected_hosts": []any{"node-a"}, "questions": []any{secMap{"question": "Does this node use the archived configuration?", "hosts": []any{"node-a"}}}, "commit_sha": sha}
	members := []secMap{{"id": int64(7), "claimed_hosts": []any{"node-a"}}}
	for _, candidate := range []secMap{
		secMerge(item, secMap{"assessment_id": "8"}), secMerge(item, secMap{"commit_sha": strings.Repeat("b", 40)}),
		secMerge(item, secMap{"rating": "low"}), secMerge(item, secMap{"questions": []any{}}), secMerge(item, secMap{"affected_hosts": []any{"node-b"}}),
	} {
		if _, e := validateFleetReport(secMap{"document": secMap{"items": []any{candidate}}, "checkout_sha": sha}, members, true); e == nil {
			t.Fatalf("unproven result accepted: %v", candidate)
		}
	}
	valid := secMap{"outcome": "not_affected", "commit_sha": sha, "rationale": rationale, "evidence": []any{secMap{"path": "go.mod", "finding": rationale}}, "recommended_action": rationale, "action": "none"}
	for _, candidate := range []secMap{secMerge(valid, secMap{"commit_sha": strings.Repeat("c", 40)}), secMerge(valid, secMap{"outcome": "fix_available"}), secMerge(valid, secMap{"action": "disable_component"}), secMerge(valid, secMap{"evidence": []any{secMap{"path": "../outside", "finding": rationale}}})} {
		if _, e := validateIncidentReport(secMap{"document": candidate, "checkout_sha": sha}); e == nil {
			t.Fatalf("unproven result accepted: %v", candidate)
		}
	}
}

func TestFleetHostEncoding(t *testing.T) {
	detail := secMap{"findings": strings.Repeat("finding", 12000)}
	raw, _ := json.Marshal(detail)
	for _, enc := range []string{"identity", "br, gzip;q=0", "gzip;q=NaN", "GZip; q=0.5", "gzip"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Encoding", enc)
		writeHostDetail(w, r, detail)
		body := w.Body.Bytes()
		if w.Header().Get("Vary") != "Accept-Encoding" {
			t.Fatal(w.Header())
		}
		if enc == "gzip" || enc == "GZip; q=0.5" {
			if w.Header().Get("Content-Encoding") != "gzip" || len(body) >= len(raw) {
				t.Fatal(w.Header())
			}
			z, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			body, err = io.ReadAll(z)
			z.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(raw, body) {
			t.Fatal(enc)
		}
		small := httptest.NewRecorder()
		writeHostDetail(small, r, secMap{})
		if small.Header().Get("Content-Encoding") != "" {
			t.Fatal("compressed small response")
		}
	}
}

func TestFleetFirewallRuleLimit(t *testing.T) {
	rules := make([]any, 301)
	for i := range rules {
		rules[i] = map[string]any{"action": "deny"}
	}
	for _, n := range []int{300, 301} {
		_, err := secFirewall(map[string]any{"active": true, "rules": rules[:n]})
		if (err == nil) != (n == 300) {
			t.Fatal(n, err)
		}
	}
}

func TestScanAggregateFindingLimit(t *testing.T) {
	findings := make([]any, 5000)
	for i := range findings {
		findings[i] = secMap{"VulnerabilityID": "CVE-2000-1234", "PkgName": "example", "InstalledVersion": "1", "Severity": "low"}
	}
	var results []any
	for range 5 {
		results = append(results, secMap{"Target": "fixture", "Vulnerabilities": findings})
	}
	body := secMap{"host": "example.test", "scanned_at": time.Now().UTC().Format(time.RFC3339), "report": secMap{"Results": results}}
	if _, err := secValidate("scan", body); err != nil {
		t.Fatal(err)
	}
	body["report"] = secMap{"Results": append(results, secMap{"Target": "overflow", "Vulnerabilities": findings[:1]})}
	if _, err := secValidate("scan", body); err == nil || !strings.Contains(err.Error(), "25000") {
		t.Fatal(err)
	}
}
