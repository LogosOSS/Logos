package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
)

func TestRecoverySettlesAnExitedStartingContainerOnce(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	s.ctx = t.Context()
	row := record{"id": 42, "status": "starting", "no_push": true, "workspace_name": "fixture"}
	a.sessions = []record{row}
	a.containerState = "exited"
	var statuses []string
	var events int
	s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch filepath.Base(req.URL.Path) {
		case "sessions_in_status":
			if row["status"] != "starting" {
				t.Error("queried the snapshot after adoption")
			}
		case "transition_session":
			var update record
			if err := json.NewDecoder(req.Body).Decode(&update); err != nil {
				return nil, err
			}
			if update["target"] == "running" {
				row["container_id"] = update["container_id"]
				row["branch_name"] = update["branch_name"]
			}
			row["status"] = update["target"]
			statuses = append(statuses, stringAt(row, "status"))
			return response(200, true), nil
		case "add_event":
			var event struct {
				Kind    string
				Payload struct {
					Status   string
					Error    *string
					ExitCode *int `json:"exit_code"`
				}
			}
			if err := json.NewDecoder(req.Body).Decode(&event); err != nil {
				return nil, err
			}
			events++
			if event.Kind != "status" || event.Payload.Status != "succeeded" || event.Payload.ExitCode == nil || *event.Payload.ExitCode != 0 || event.Payload.Error != nil {
				t.Errorf("unexpected event %+v", event)
			}
			return response(200, nil), nil
		}
		return a.store(req)
	})
	s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1.45/containers/box/logs":
			return response(204, nil), nil
		case "/v1.45/containers/box/json":
			return response(200, record{"State": record{"Status": "exited", "ExitCode": 0}}), nil
		}
		return a.docker(req)
	})
	if err := s.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.tasks.Wait()
	if row["container_id"] != "box" || row["branch_name"] != branchName(42, "fixture") || !slices.Equal(statuses, []string{"running", "finalizing", "succeeded"}) {
		t.Fatal(row, statuses)
	}
	if events != 1 || !slices.Equal(a.actions, []string{"containers/box"}) || s.held() != 0 || len(s.jobs) != 0 {
		t.Fatal(events, a.actions, s.held(), s.jobs)
	}
}
