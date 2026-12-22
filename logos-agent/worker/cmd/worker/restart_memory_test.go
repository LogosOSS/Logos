package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func restartContainers(kinds ...string) []containerRow {
	rows := make([]containerRow, 0, len(kinds))
	for i, kind := range kinds {
		labels := map[string]string{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": "7"}
		if kind != "agent" {
			labels["logos.agent."+kind] = "true"
		}
		rows = append(rows, containerRow{ID: fmt.Sprintf("box-%d", i), State: "running", Labels: labels})
	}
	return rows
}

func TestRestartReservesEverySurvivingContainerBeforeAdmission(t *testing.T) {
	for _, kinds := range [][]string{{"helper"}, {"helper", "screenshot", "screenshot", "agent"}} {
		t.Run(strings.Join(kinds, "-"), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := newAdmission(t)
				s := a.manager
				s.ctx = t.Context()
				s.w.hostMB, s.w.budgetMB, s.w.cfg.defaultMB = 11600, 5800, 4096
				a.candidate = record{"id": 42, "model": "small"}
				rows := restartContainers(kinds...)
				if len(rows) > 1 {
					// Leftover limits come from Docker even after the default changed.
					s.w.cfg.defaultMB = 1024
					a.candidate["memory_override_mb"] = 4096
				}
				start := time.Now()
				s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					switch {
					case req.URL.Path == "/v1.45/containers/json":
						return response(200, rows), nil
					case req.Method == "POST" && strings.HasSuffix(req.URL.Path, "/stop"):
						return response(204, nil), nil
					case req.Method == "DELETE" && req.URL.Query().Get("force") == "true":
						return response(500, nil), nil
					case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/json"):
						switch {
						case time.Since(start) >= 10*time.Second:
							return response(404, nil), nil
						case time.Since(start) >= 5*time.Second:
							return response(503, nil), nil
						}
						return response(200, record{"State": record{"Status": "running"}, "HostConfig": record{"Memory": (4096 << 20) - 1}}), nil
					default:
						return nil, fmt.Errorf("unexpected daemon request: %s %s", req.Method, req.URL)
					}
				})
				if err := s.reconcile(s.ctx); err != nil {
					t.Fatal(err)
				}
				if err := s.schedule(s.ctx); err != nil || len(a.claims) != 0 || s.held() != len(rows)*4096 {
					t.Fatal(err, a.claims, s.held())
				}
				synctest.Wait()
				time.Sleep(5 * time.Second)
				synctest.Wait()
				if s.held() != len(rows)*4096 {
					t.Fatal("released after a failed inspection", s.held())
				}
				time.Sleep(5 * time.Second)
				s.tasks.Wait()
				if err := s.schedule(s.ctx); err != nil || len(a.claims) != 1 || s.held() != 0 {
					t.Fatal(err, a.claims, s.held())
				}
			})
		})
	}
}

func TestRestartRequiresAccountableContainers(t *testing.T) {
	for _, scenario := range []string{"inventory", "missing id", "inspection", "missing limit", "active helper", "gone", "created", "exited", "dead"} {
		t.Run(scenario, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			if scenario == "active helper" {
				a.sessions = []record{{"id": 7, "status": "finalizing", "no_push": true}}
			}
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1.45/containers/json":
					if scenario == "inventory" {
						return response(500, nil), nil
					}
					rows := restartContainers("helper")
					if scenario == "missing id" {
						rows[0].ID = ""
					}
					return response(200, rows), nil
				case "/v1.45/containers/box-0/stop":
					return response(204, nil), nil
				case "/v1.45/containers/box-0":
					return response(500, nil), nil
				case "/v1.45/containers/box-0/json":
					state, limit := scenario, int64(0)
					switch scenario {
					case "inspection":
						return response(500, nil), nil
					case "gone":
						return response(404, nil), nil
					case "missing limit":
						state = "paused"
					case "active helper":
						state, limit = "paused", int64(4096<<20)
					}
					return response(200, record{"State": record{"Status": state}, "HostConfig": record{"Memory": limit}}), nil
				default:
					return nil, fmt.Errorf("unexpected daemon request: %s %s", req.Method, req.URL)
				}
			})
			switch scenario {
			case "gone", "created", "exited", "dead":
				s.ctx = t.Context()
				if err := s.reconcile(s.ctx); err != nil || s.held() != 0 {
					t.Fatal(err, s.held())
				}
			default:
				if err := s.start(t.Context()); err == nil {
					s.stopCalls()
					s.tasks.Wait()
					t.Fatal("started with an unaccounted container")
				}
				if len(s.jobs) != 0 || s.held() != 0 {
					t.Fatal(s.held(), len(s.jobs))
				}
			}
		})
	}
}
