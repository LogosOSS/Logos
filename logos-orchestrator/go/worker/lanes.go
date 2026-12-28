package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A model-scoped nightly recovery journal identifies the model and the lane
// held for it. Earlier journal versions can restore lanes across this worker.
type LaneHold struct {
	Model       string `json:"model"`
	Lane        string `json:"lane_id"`
	ModelScoped bool   `json:"model_scoped"`
}
type LaneHoldStore interface {
	LaneHolds(context.Context, int64) ([]LaneHold, error)
}

func (p Postgres) LaneHolds(ctx context.Context, id int64) ([]LaneHold, error) {
	return readLaneHolds(ctx, p.DB, id)
}
func readLaneHolds(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, id int64) ([]LaneHold, error) {
	rows, err := q.QueryContext(ctx, `SELECT recovery FROM nightly_benchmarks WHERE recovery->>'provider_id'=$1`, strconv.FormatInt(id, 10))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var holds []LaneHold
	for rows.Next() {
		var h LaneHold
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &h); err != nil {
			return nil, err
		}
		holds = append(holds, h)
	}
	return holds, rows.Err()
}

type laneRequest struct {
	Key      *string          `json:"logos_key"`
	Provider *int64           `json:"provider_id"`
	Lane     *string          `json:"lane_id"`
	Lanes    []map[string]any `json:"lanes"`
	Level    *int             `json:"level"`
	Mode     *string          `json:"mode"`
	Updates  map[string]any   `json:"updates"`
}

func (in laneRequest) params(action string) (map[string]any, bool) {
	if action == "apply_lanes" {
		if in.Lanes == nil {
			return nil, false
		}
		for _, lane := range in.Lanes {
			if lane == nil {
				return nil, false
			}
		}
		return map[string]any{"lanes": in.Lanes}, true
	}
	if in.Lane == nil {
		return nil, false
	}
	p := map[string]any{"lane_id": *in.Lane}
	switch action {
	case "sleep_lane":
		if in.Level == nil || in.Mode == nil {
			return nil, false
		}
		p["level"], p["mode"] = *in.Level, *in.Mode
	case "reconfigure_lane":
		if in.Updates == nil {
			return nil, false
		}
		p["updates"] = in.Updates
	}
	return p, true
}

func mutationHeld(holds []LaneHold, runtime map[string]json.RawMessage, action string, in laneRequest) string {
	if len(holds) == 0 {
		return ""
	}
	var lanes []struct {
		ID     string `json:"lane_id"`
		Model  string `json:"model"`
		Config struct {
			Model string `json:"model"`
		} `json:"lane_config"`
	}
	_ = json.Unmarshal(runtime["lanes"], &lanes)
	var id, live, desired string
	if in.Lane != nil {
		id = strings.NewReplacer("/", "_", ":", "_").Replace(strings.TrimSpace(*in.Lane))
	}
	for _, lane := range lanes {
		if lane.ID == id {
			live, desired = lane.Model, lane.Config.Model
			break
		}
	}
	next, _ := in.Updates["model"].(string)
	for _, h := range holds {
		if !h.ModelScoped || h.Model == "" || action == "apply_lanes" {
			return "Worker is reserved for nightly benchmarks"
		}
		if id != "" && h.Lane == id || h.Model == live || h.Model == desired || h.Model == next {
			return "The lane is reserved for nightly benchmarks"
		}
	}
	if live == "" && desired == "" {
		return "The lane is reserved for nightly benchmarks"
	}
	return ""
}

func (a *API) laneAction(w http.ResponseWriter, r *http.Request, action string, timeout time.Duration) {
	level, mode := 1, "wait"
	in := laneRequest{Level: &level, Mode: &mode}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20))
	decoder.UseNumber()
	if decoder.Decode(&in) != nil || in.Key == nil || in.Provider == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid lane request"})
		return
	}
	params, ok := in.params(action)
	if !ok {
		writeJSON(w, 422, map[string]string{"detail": "Invalid lane request"})
		return
	}
	if !a.requireAdmin(w, r, *in.Key) {
		return
	}
	snap, err := a.Registry.Snapshot(*in.Provider)
	if err != nil {
		writeJSON(w, 503, map[string]string{"error": err.Error()})
		return
	}
	holds, err := a.LaneHolds.LaneHolds(r.Context(), *in.Provider)
	if err != nil {
		writeJSON(w, 503, map[string]string{"error": "Could not read benchmark reservations"})
		return
	}
	if reason := mutationHeld(holds, snap.Runtime, action, in); reason != "" {
		writeJSON(w, 502, map[string]string{"error": reason})
		return
	}
	ctx, stop := context.WithTimeout(r.Context(), timeout)
	defer stop()
	// Bind the command to the same worker session whose lane and reservation we checked.
	a.Registry.mu.Lock()
	s := a.Registry.sessions[*in.Provider]
	same := s != nil && s.ID == snap.ID
	a.Registry.mu.Unlock()
	if !same {
		writeJSON(w, 503, map[string]string{"error": ErrOffline.Error()})
		return
	}
	reply, err := a.Registry.adminLaneCommand(ctx, s, action, params, func() bool {
		if s.benchmark == nil {
			return true
		}
		if action == "apply_lanes" || in.Lane == nil {
			return false
		}
		next, _ := in.Updates["model"].(string)
		return !a.Registry.benchmarkLaneHeld(s, *in.Lane) && (next == "" || !a.Registry.benchmarkHeldLocked(s.Provider, next, *in.Lane))
	})
	if errors.Is(err, errColdSuperseded) {
		writeJSON(w, 502, map[string]string{"error": "The lane is reserved for benchmarks"})
		return
	}
	if err != nil {
		message := err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			message = "Command timeout waiting for worker response"
		}
		writeJSON(w, 503, map[string]string{"error": message})
		return
	}
	if !reply.Success {
		if reply.Reason == hostRAMPressure || reply.Reason == sleepConflict {
			writeJSON(w, 409, map[string]string{"error": reply.Error})
			return
		}
		message := reply.Error
		if message == "" {
			message = "unknown worker command error"
		}
		writeJSON(w, 502, map[string]string{"error": message})
		return
	}
	if len(reply.Result) == 0 {
		reply.Result = json.RawMessage("{}")
	}
	writeJSON(w, 200, reply.Result)
}
