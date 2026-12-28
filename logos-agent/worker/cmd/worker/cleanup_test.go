package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestCleanupSweepsAllPagesAndRetriesDeferredWork(t *testing.T) {
	w := newAdmission(t).manager.w
	var cursors, acks []int64
	var removals []string
	w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/volumes/pending") {
			var page struct{ After int64 }
			if err := json.NewDecoder(req.Body).Decode(&page); err != nil {
				return nil, err
			}
			cursors = append(cursors, page.After)
			if len(cursors) > 4 {
				return nil, fmt.Errorf("cleanup sweep did not stop")
			}
			var rows []retiredWorkspace
			for id := page.After + 1; id <= 5 && len(rows) < 2; id++ {
				r := retiredWorkspace{ID: id, Checkout: fmt.Sprintf("logos_agent_ws_%d", id), Cache: fmt.Sprintf("logos_agent_cache_%d", id)}
				if id == 2 {
					r.Cache += "/invalid"
				}
				rows = append(rows, r)
			}
			return response(200, rows), nil
		}
		var id int64
		if _, err := fmt.Sscanf(req.URL.Path, "/api/worker/v1/volumes/%d/removed", &id); err != nil {
			return nil, err
		}
		acks = append(acks, id)
		return response(200, nil), nil
	})
	w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		name := strings.TrimPrefix(req.URL.Path, "/v1.45/volumes/")
		removals = append(removals, name)
		if name == "logos_agent_ws_1" {
			return response(500, nil), nil
		}
		if name == "logos_agent_ws_4" {
			return response(404, nil), nil
		}
		return response(204, nil), nil
	})
	if err := w.cleanup(t.Context()); err == nil || !strings.Contains(err.Error(), "deferred for 2") {
		t.Fatal(err)
	}
	if !slices.Equal(cursors, []int64{0, 2, 4, 5}) || !slices.Equal(acks, []int64{3, 4, 5}) {
		t.Fatal(cursors, acks)
	}
	if !slices.Equal(removals, []string{"logos_agent_ws_1", "logos_agent_ws_3", "logos_agent_cache_3", "logos_agent_ws_4", "logos_agent_cache_4", "logos_agent_ws_5", "logos_agent_cache_5"}) {
		t.Fatal(removals)
	}

	// A Core without cursor support can return the same blocked ID on every page.
	cursors = nil
	w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var page struct{ After int64 }
		if err := json.NewDecoder(req.Body).Decode(&page); err != nil {
			return nil, err
		}
		cursors = append(cursors, page.After)
		if len(cursors) > 2 {
			return nil, fmt.Errorf("repeated page")
		}
		return response(200, []retiredWorkspace{{1, "logos_agent_ws_1", "logos_agent_cache_1"}}), nil
	})
	if err := w.cleanup(t.Context()); err == nil || !slices.Equal(cursors, []int64{0, 1}) {
		t.Fatal(err, cursors)
	}
}

func TestRetiredVolumeOnlyRemovesStoppedManagedContainers(t *testing.T) {
	const name = "logos_agent_ws_fixture"
	for _, tc := range []struct {
		state            string
		managed, removed bool
	}{
		{"created", true, true}, {"exited", true, true}, {"dead", true, true},
		{"running", true, false}, {"paused", true, false}, {"exited", false, false},
	} {
		t.Run(fmt.Sprintf("%s-%t", tc.state, tc.managed), func(t *testing.T) {
			volumes, containers := 0, 0
			e := &engine{http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				switch req.Method + " " + req.URL.Path {
				case "DELETE /v1.45/volumes/" + name:
					if q.Get("force") != "false" {
						t.Error("forced volume removal")
					}
					volumes++
					if volumes == 1 {
						return response(409, nil), nil
					}
					return response(204, nil), nil
				case "GET /v1.45/containers/json":
					if q.Get("all") != "true" || q.Get("filters") != `{"volume":["logos_agent_ws_fixture"]}` {
						t.Error(q)
					}
					labels := map[string]string{ownerLabel: "previous"}
					if tc.managed {
						labels["logos.agent.managed"] = "true"
					}
					return response(200, []containerRow{{ID: "fixture", State: tc.state, Labels: labels}}), nil
				case "DELETE /v1.45/containers/fixture":
					if q.Get("force") != "false" {
						t.Error("forced container removal")
					}
					containers++
					return response(204, nil), nil
				default:
					return nil, fmt.Errorf("unexpected Docker request %s", req.URL)
				}
			})}}
			err := e.removeRetiredVolume(t.Context(), name)
			if tc.removed {
				if err != nil || containers != 1 || volumes != 2 {
					t.Fatal(err, containers, volumes)
				}
			} else if err == nil || containers != 0 || volumes != 1 {
				t.Fatal(err, containers, volumes)
			}
		})
	}
}
