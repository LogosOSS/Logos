package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionEnvironmentKeepsTheModelGatewayOffTheProxy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		linked bool
		proxy  string
	}{
		{"linked", true, "http://proxy.example:3128"},
		{"platform", false, "http://proxy.example:3128"},
		{"disabled", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOGOS_AGENT_EGRESS_PROXY_URL", tc.proxy)
			s := followupFixture(t, record{}).s
			row := record{"id": 3}
			if tc.linked {
				row["team_repository_id"], row["repo_slug"] = 42, "example/project"
			}
			var stored string
			var credential bool
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch filepath.Base(req.URL.Path) {
				case "get_instructions":
					return response(200, record{"environment_notes": "custom"}), nil
				case "sandbox_permissions":
					return response(200, record{"agent_egress_hosts": []string{"packages.example"}}), nil
				case "update_session":
					var args record
					if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
						return nil, err
					}
					if text, ok := args["environment_notes"].(string); ok {
						stored = text
					}
					credential = credential || stringAt(args, "egress_token_hash") != ""
					return response(200, nil), nil
				default:
					return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
				}
			})
			vars := map[string]string{"ANTHROPIC_BASE_URL": "http://gateway.example:8080/v1"}
			if err := s.sessionNotes(t.Context(), row, vars); err != nil {
				t.Fatal(err)
			}
			if stored == "" || stored != vars["LOGOS_SESSION_ENVIRONMENT_NOTES"] {
				t.Fatal("session did not receive the recorded instructions")
			}
			for _, key := range []string{"HTTP_PROXY", "http_proxy"} {
				if _, ok := vars[key]; ok {
					t.Errorf("%s would proxy plain HTTP", key)
				}
			}
			if tc.linked && vars["LOGOS_CACHE_DIR"] != "/cache" {
				t.Error("cache missing")
			}
			if !tc.linked {
				if _, ok := vars["LOGOS_CACHE_DIR"]; ok || stored != "custom" {
					t.Error("unexpected platform cache or notes")
				}
			}
			if !tc.linked || tc.proxy == "" {
				for _, key := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
					if _, ok := vars[key]; ok {
						t.Errorf("unexpected %s", key)
					}
				}
				if credential || strings.Contains(stored, "packages.example") {
					t.Error("unexpected egress grant")
				}
				return
			}
			proxy := vars["HTTPS_PROXY"]
			u, err := url.Parse(proxy)
			if err != nil || u.Host != "proxy.example:3128" || u.User == nil || u.User.Username() != "session-3" || vars["https_proxy"] != proxy || !credential {
				t.Error("invalid authenticated HTTPS proxy")
			}
			if vars["NO_PROXY"] != "gateway.example,localhost,127.0.0.1" || vars["no_proxy"] != vars["NO_PROXY"] {
				t.Error("missing gateway bypass")
			}
		})
	}
}
