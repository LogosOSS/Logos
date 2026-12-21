package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"logos.local/orchestrator/identity"
)

type operatorStore interface {
	rootNodeStore
	ClearUnsupported(context.Context, int64, string) (bool, error)
	insights(context.Context, int64, []string) (insightData, error)
	MarkUnload(context.Context, int64, string, float64, bool) error
	Config(context.Context, int64) (NodeConfig, error)
	Settings(context.Context, int64) (NodeSettings, error)
	ReplaceConfig(context.Context, int64, int64, *int64, []ConfigEntry) (int64, bool, error)
	ReplaceSettings(context.Context, int64, int64, *int64, map[string]json.RawMessage) (int64, bool, error)
	LaneHolds(context.Context, int64) ([]LaneHold, error)
}
type Operations struct {
	BenchmarkInsights func(context.Context, int64, map[string]map[string]any) (map[string]map[string]any, error)
	Registry          *Registry
	Store             operatorStore
	Secret            string
}

const operatorNode = "POST /internal/logosnode/"

func (o Operations) Routes(m *http.ServeMux) {
	o.rootNodeRoutes(m)
	m.HandleFunc("POST /internal/maintenance/calibration/release", o.releaseCalibrationClaim)
	m.HandleFunc(operatorNode+"node_config/insights", o.nodeInsights)
	for path, check := range map[string]bool{"add": false, "load_status": true} {
		m.HandleFunc(operatorNode+"lanes/"+path, func(w http.ResponseWriter, q *http.Request) { o.manual(w, q, check) })
	}
	for _, path := range []string{"calibrate_uncalibrated", "retry_calibration", "stop_calibration"} {
		m.HandleFunc(operatorNode+path, func(w http.ResponseWriter, q *http.Request) { o.calibrate(w, q, path) })
	}
	m.HandleFunc("POST /internal/lane_lock_changed", o.lockChanged)
	for path, cmd := range map[string]string{"sleep": "sleep_lane", "wake": "wake_lane", "delete": "delete_lane", "drain": "drain", "restart": "restart"} {
		m.HandleFunc(operatorNode+"lanes/"+path, func(w http.ResponseWriter, r *http.Request) { o.laneCall(w, r, cmd) })
	}
	for _, kind := range []string{"node_config", "node_settings"} {
		for _, action := range []string{"get", "replace"} {
			m.HandleFunc(operatorNode+kind+"/"+action, func(w http.ResponseWriter, r *http.Request) { o.configuration(w, r, kind, action == "replace") })
		}
	}
}
func (o Operations) read(w http.ResponseWriter, r *http.Request, v any) bool {
	if !identity.AuthorizeInternal(w, r, o.Secret, "Internal endpoint disabled") {
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20))
	d.UseNumber()
	if d.Decode(v) != nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid request"})
		return false
	}
	return true
}
func opError(w http.ResponseWriter, code int, s string) {
	writeJSON(w, code, map[string]string{"error": s})
}
func (o Operations) opSession(id int64) (*session, bool) {
	o.Registry.mu.Lock()
	defer o.Registry.mu.Unlock()
	s, err := o.Registry.active(id)
	return s, err == nil
}
func (o Operations) supports(s *session, action string) bool {
	o.Registry.mu.Lock()
	defer o.Registry.mu.Unlock()
	return s != nil && o.Registry.sessions[s.Provider] == s && s.actions[action]
}
func (o Operations) workerCommand(ctx context.Context, s *session, action string, params map[string]any, timeout time.Duration) (Frame, error) {
	if s == nil {
		return Frame{}, ErrOffline
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return o.Registry.command(ctx, s.Provider, action, params, s)
}

type configurationInput struct {
	Provider *int64                     `json:"provider_id"`
	Revision *int64                     `json:"expected_revision"`
	User     *int64                     `json:"user_id"`
	Entries  []ConfigEntry              `json:"entries"`
	Settings map[string]json.RawMessage `json:"settings"`
}

func (o Operations) configuration(w http.ResponseWriter, r *http.Request, kind string, replace bool) {
	in := configurationInput{Settings: map[string]json.RawMessage{}}
	if o.read(w, r, &in) {
		o.applyConfiguration(w, r, kind, replace, in)
	}
}
func (o Operations) applyConfiguration(w http.ResponseWriter, r *http.Request, kind string, replace bool, in configurationInput) {
	if in.Provider == nil || replace && (in.Revision == nil || *in.Revision < 0 || (kind == "node_config" && (in.Entries == nil || len(in.Entries) > 1000)) || kind == "node_settings" && (in.Settings == nil || len(in.Settings) > 32)) {
		writeJSON(w, 422, map[string]string{"detail": "Invalid node configuration request"})
		return
	}
	ctx := r.Context()
	id := *in.Provider
	config, err := o.Store.Config(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		opError(w, 404, fmt.Sprintf("Provider %d not found", id))
		return
	}
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	var settings NodeSettings
	if kind == "node_settings" {
		settings, err = o.Store.Settings(ctx, id)
		if err != nil {
			opError(w, 503, "Provider database unavailable")
			return
		}
	}
	if !replace {
		if kind == "node_config" {
			writeJSON(w, 200, struct {
				NodeConfig
				ID int64 `json:"provider_id"`
			}{config, id})
		} else {
			writeJSON(w, 200, struct {
				NodeSettings
				ID int64 `json:"provider_id"`
			}{settings, id})
		}
		return
	}
	s, _ := o.opSession(id)
	var rev int64
	var saved bool
	if kind == "node_config" {
		problems := validateOperatorEntries(in.Entries)
		if len(problems) > 0 {
			configError(w, problems, in.Entries)
			return
		}
		if len(in.Entries) > 0 {
			if s == nil {
				opError(w, 503, "Worker not connected")
				return
			}
			if !o.supports(s, "validate_node_config") {
				opError(w, 409, "The worker is too old to validate a configuration; update it first")
				return
			}
			f, e := o.workerCommand(ctx, s, "validate_node_config", map[string]any{"entries": in.Entries}, 30*time.Second)
			if e != nil {
				if errors.Is(e, ErrOffline) || errors.Is(e, ErrStale) {
					opError(w, 503, "Worker not connected")
				} else {
					opError(w, 502, "The worker could not validate the configuration: "+e.Error())
				}
				return
			}
			if !f.Success {
				problems = f.Errors
				if len(problems) == 0 {
					problems = strings.Split(f.Error, "; ")
				}
				configError(w, problems, in.Entries)
				return
			}
		}
		rev, saved, err = o.Store.ReplaceConfig(ctx, id, *in.Revision, in.User, in.Entries)
	} else {
		changed := maps.Clone(in.Settings)
		if settings.Revision == *in.Revision {
			for k, v := range changed {
				var a, b any
				if prev, ok := settings.Settings[k]; ok && json.Unmarshal(v, &a) == nil && json.Unmarshal(prev, &b) == nil && reflect.DeepEqual(a, b) {
					delete(changed, k)
				}
			}
		}
		if problems := settingProblems(changed); len(problems) > 0 {
			items := []map[string]string{}
			for _, p := range problems {
				k, text, _ := strings.Cut(p, ": ")
				items = append(items, map[string]string{"key": k, "message": text})
			}
			writeJSON(w, 400, map[string]any{"error": strings.Join(problems, "; "), "errors": items})
			return
		}
		rev, saved, err = o.Store.ReplaceSettings(ctx, id, *in.Revision, in.User, in.Settings)
	}
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	if !saved {
		if kind == "node_config" {
			opError(w, 409, fmt.Sprintf("Configuration changed meanwhile (revision %d); reload it", rev))
		} else {
			opError(w, 409, fmt.Sprintf("Settings changed meanwhile (revision %d); reload them", rev))
		}
		return
	}
	action := "sync_" + kind
	var push struct {
		Applied  bool     `json:"applied"`
		Deferred bool     `json:"deferred"`
		Restart  []string `json:"restart_needed"`
	}
	if o.supports(s, action) {
		params := map[string]any{"revision": rev, "yaml_imported": true}
		if kind == "node_config" {
			params["entries"] = in.Entries
		} else {
			params["settings"] = in.Settings
		}
		f, e := o.workerCommand(ctx, s, action, params, 20*time.Second)
		if e == nil && f.Success {
			_ = json.Unmarshal(f.Result, &push)
		}
	}
	if kind == "node_config" {
		writeJSON(w, 200, map[string]any{"provider_id": id, "config_revision": rev})
		return
	}
	if push.Restart == nil {
		push.Restart = []string{}
	}
	writeJSON(w, 200, map[string]any{"provider_id": id, "settings_revision": rev, "applied": push.Applied, "deferred": push.Deferred, "restart_needed": push.Restart})
}
func configError(w http.ResponseWriter, errors []string, entries []ConfigEntry) {
	items := []map[string]any{}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Model)
	}
	slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
	for _, msg := range errors {
		item := map[string]any{"model": nil, "key": nil, "suggestion": nil}
		if i := strings.LastIndex(msg, "(did you mean "); i >= 0 && strings.HasSuffix(msg, "?)") {
			item["suggestion"] = strings.TrimSuffix(msg[i+14:], "?)")
			msg = strings.TrimSpace(msg[:i])
		}
		for _, name := range names {
			if strings.HasPrefix(msg, name+": ") {
				item["model"] = name
				msg = strings.TrimPrefix(msg, name+": ")
				if k, rest, found := strings.Cut(msg, ": "); found && operatorKey.MatchString(k) {
					item["key"] = k
					msg = rest
				}
				break
			}
		}
		item["message"] = msg
		items = append(items, item)
	}
	writeJSON(w, 400, map[string]any{"error": strings.Join(errors, "; "), "errors": items})
}
