package main

import (
	"net/http"
	"testing"
)

func TestBudgetUsesReportedDockerHost(t *testing.T) {
	for _, tc := range []struct {
		name          string
		host, budget  int
		share         float64
		wantMB, slots int
	}{
		{"half", 11600, 0, .5, 5800, 1},
		{"explicit", 11600, 12288, .5, 12288, 3},
		{"smaller than a session", 4000, 0, 1, 4000, 0},
		{"share above one", 11600, 0, 1.1, 11600, 2},
		{"negative share", 11600, 0, -1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAdmission(t).manager
			w := s.w
			w.cfg.defaultMB, w.cfg.budgetMB, w.cfg.hostShare = 4096, tc.budget, tc.share
			w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.Method != "GET" || req.URL.Path != "/v1.45/info" {
					t.Fatal(req.URL.Path)
				}
				return response(200, record{"ID": "fixture", "MemTotal": int64(tc.host)<<20 + 17}), nil
			})
			info, err := w.readEngineBudget(t.Context())
			slots, mb := s.parallel(nil, nil)
			if err != nil || info.ID != "fixture" || w.hostMB != tc.host || w.budgetMB != tc.wantMB || slots != tc.slots || mb != 4096 {
				t.Fatal(info, err, w.hostMB, w.budgetMB, slots, mb)
			}
		})
	}
}

func TestBudgetRequiresTheContainerHost(t *testing.T) {
	for _, code := range []int{200, 500} {
		w := newAdmission(t).manager.w
		w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			return response(code, record{"MemTotal": 0}), nil
		})
		if _, err := w.readEngineBudget(t.Context()); err == nil {
			t.Errorf("accepted missing Docker memory with HTTP %d", code)
		}
	}
}

func TestAdmissionUsesRequestedMemoryBesideReservations(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	s.w.hostMB, s.w.budgetMB, s.w.cfg.defaultMB = 11600, 8192, 1024
	a.reserved = 3072
	a.candidate = record{"id": 42, "model": "small"}
	for _, mb := range []int{8193, 6144, 5120} {
		a.candidate["memory_override_mb"] = mb
		if err := s.schedule(t.Context()); err != nil {
			t.Fatal(err)
		}
		if mb > 5120 && len(a.claims) != 0 {
			t.Fatal("overcommitted", a.claims)
		}
	}
	if len(a.claims) != 1 || idAt(a.claims[0], "memory_mb") != 5120 {
		t.Fatal(a.claims)
	}
}
