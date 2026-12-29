package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	PrepareConfig(context.Context, int64, NodeConfig, []ConfigEntry) (ConfigPlan, []string, error)
	SaveConfig(context.Context, int64, int64, *int64, ConfigPlan) (int64, bool, ConfigEffects, error)
	ForgetDeletedModel(context.Context, string) ([]int64, []int64, error)
	ReplaceSettings(context.Context, int64, int64, *int64, map[string]json.RawMessage) (int64, bool, error)
	LaneHolds(context.Context, int64) ([]LaneHold, error)
	Platform(context.Context, int64) (string, error)
	shareSource(context.Context, int64, string) (shareSource, error)
	shareProviders(context.Context, int64, string) ([]shareProvider, error)
	shareCalibrations(context.Context, string, []int64) (map[int64]string, error)
	shareStates(context.Context, int64, string) (map[int64]string, error)
	setShare(context.Context, int64, string, int64, string, *int64) error
	shareSources(context.Context) ([]shareSourceRef, error)
	pruneShares(context.Context) error
	excludeModel(context.Context, int64, string, *int64) (bool, error)
	liftExclusion(context.Context, int64, string) error
	audit(ctx context.Context, action string, provider int64, user *int64, after map[string]any) error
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
	m.HandleFunc(operatorNode+"node_config/shares", o.shares)
	m.HandleFunc(operatorNode+"node_config/share_add", o.shareAdd)
	m.HandleFunc(operatorNode+"node_config/share_remove", o.shareRemove)
	m.HandleFunc(operatorNode+"node_config/share_apply", o.shareApply)
	for path, check := range map[string]bool{"add": false, "load_status": true} {
		m.HandleFunc(operatorNode+"lanes/"+path, func(w http.ResponseWriter, q *http.Request) { o.manual(w, q, check) })
	}
	for _, path := range []string{"calibrate_uncalibrated", "retry_calibration", "stop_calibration"} {
		m.HandleFunc(operatorNode+path, func(w http.ResponseWriter, q *http.Request) { o.calibrate(w, q, path) })
	}
	m.HandleFunc("POST /internal/lane_lock_changed", o.lockChanged)
	m.HandleFunc("POST /internal/model_deleted", o.modelDeleted)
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

// deviceMode is the platform the connected worker reports, empty if it is offline.
func (o Operations) deviceMode(s *session) string {
	if s == nil {
		return ""
	}
	o.Registry.mu.Lock()
	defer o.Registry.mu.Unlock()
	var devices struct {
		Mode string `json:"mode"`
	}
	_ = json.Unmarshal(s.Runtime["devices"], &devices)
	return devices.Mode
}

// nodePlatform is the platform of a node: the live report of a connected worker, else the stored value.
func (o Operations) nodePlatform(ctx context.Context, id int64, s *session) string {
	switch o.deviceMode(s) {
	case "metal":
		return "metal"
	case "nvidia":
		return "cuda"
	}
	if platform, err := o.Store.Platform(ctx, id); err == nil {
		return platform
	}
	return ""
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
	if kind == "node_config" {
		o.saveNodeConfig(w, ctx, s, id, config, in)
		return
	}
	o.saveNodeSettings(w, ctx, s, id, settings, in)
}

func (o Operations) workerAcceptsEntries(w http.ResponseWriter, ctx context.Context, s *session, entries []ConfigEntry) bool {
	if len(entries) == 0 {
		return true
	}
	if s == nil {
		opError(w, 503, "Worker not connected")
		return false
	}
	if !o.supports(s, "validate_node_config") {
		opError(w, 409, "The worker is too old to validate a configuration; update it first")
		return false
	}
	f, err := o.workerCommand(ctx, s, "validate_node_config", map[string]any{"entries": entries}, 30*time.Second)
	if errors.Is(err, ErrOffline) || errors.Is(err, ErrStale) {
		opError(w, 503, "Worker not connected")
		return false
	}
	if err != nil {
		opError(w, 502, "The worker could not validate the configuration: "+err.Error())
		return false
	}
	if !f.Success {
		problems := f.Errors
		if len(problems) == 0 {
			problems = strings.Split(f.Error, "; ")
		}
		configError(w, problems, entries)
	}
	return f.Success
}

func (o Operations) saveNodeConfig(w http.ResponseWriter, ctx context.Context, s *session, id int64, config NodeConfig, in configurationInput) {
	if problems := configNames(in.Entries); len(problems) > 0 {
		configError(w, problems, in.Entries)
		return
	}
	plan, problems, err := o.Store.PrepareConfig(ctx, id, config, in.Entries)
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	if len(problems) > 0 {
		configError(w, problems, in.Entries)
		return
	}
	if !o.workerAcceptsEntries(w, ctx, s, plan.validationEntries(plan.Entries)) {
		return
	}
	// The save and the record of the deleted models are one decision: the automatic sharing reads the list and the sharing states under
	// the same lock, so it cannot connect a model again between the two.
	unlock := o.lockShares()
	// Snapshot the reported models before the worker synchronizes: a status arriving during the wait already omits the deleted ones.
	reported := o.reportedModels(s)
	rev, saved, effects, err := o.Store.SaveConfig(ctx, id, *in.Revision, in.User, plan)
	if err != nil {
		unlock()
		opError(w, 503, "Provider database unavailable")
		return
	}
	if !saved {
		unlock()
		opError(w, 409, fmt.Sprintf("Configuration changed meanwhile (revision %d); reload it", rev))
		return
	}
	if o.supports(s, "sync_node_config") {
		_, _ = o.workerCommand(ctx, s, "sync_node_config", map[string]any{"revision": rev, "yaml_imported": true, "entries": plan.Entries}, 20*time.Second)
	}
	o.applyConfigEffects(ctx, effects)
	var removed []string
	if before, err := configEntries(config); err == nil {
		removed = deletedNames(before, plan.Entries, reported)
	}
	o.excludeDeletedModels(ctx, id, config, plan.Entries, reported, in.User)
	unlock()
	o.unloadModelLanes(ctx, s, removed)
	o.Registry.requestAutoShare(id)
	writeJSON(w, 200, map[string]any{"provider_id": id, "config_revision": rev})
}

func (o Operations) saveNodeSettings(w http.ResponseWriter, ctx context.Context, s *session, id int64, settings NodeSettings, in configurationInput) {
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
	if platform := o.nodePlatform(ctx, id, s); platform == "cuda" {
		var wrong []string
		for _, k := range metalSettings {
			if _, set := changed[k]; set {
				wrong = append(wrong, k+": only a Metal worker uses this setting")
			}
		}
		if len(wrong) > 0 {
			writeJSON(w, 400, map[string]any{"error": strings.Join(wrong, "; ")})
			return
		}
	}
	rev, saved, err := o.Store.ReplaceSettings(ctx, id, *in.Revision, in.User, in.Settings)
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	if !saved {
		opError(w, 409, fmt.Sprintf("Settings changed meanwhile (revision %d); reload them", rev))
		return
	}
	var push struct {
		Applied  bool     `json:"applied"`
		Deferred bool     `json:"deferred"`
		Restart  []string `json:"restart_needed"`
	}
	if o.supports(s, "sync_node_settings") {
		f, e := o.workerCommand(ctx, s, "sync_node_settings", map[string]any{"revision": rev, "yaml_imported": true, "settings": in.Settings}, 20*time.Second)
		if e == nil && f.Success {
			_ = json.Unmarshal(f.Result, &push)
		}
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

// reportedModels are the models that the worker of a session announces. The worker replaces its model list with the stored
// entries when it takes a configuration, so a model without an entry leaves the worker with the next save.
func (o Operations) reportedModels(s *session) []string {
	if o.Registry == nil || s == nil {
		return nil
	}
	o.Registry.mu.Lock()
	defer o.Registry.mu.Unlock()
	return append(slices.Clone(s.Capabilities), s.Configured...)
}

// deletedNames are the models that a save removed from a node: the models of the stored configuration and the models that the
// worker announced without an entry, as far as the new list does not hold them. The result is sorted and has no duplicates.
func deletedNames(before, after []ConfigEntry, reported []string) []string {
	names := slices.Clone(reported)
	for _, entry := range before {
		names = append(names, entry.Model)
	}
	slices.Sort(names)
	return slices.DeleteFunc(slices.Compact(names), func(name string) bool {
		return strings.TrimSpace(name) == "" || slices.IndexFunc(after, func(e ConfigEntry) bool { return e.Model == name }) >= 0
	})
}

// unloadModelLanes stops the lanes of a node that still serve a model whose configuration was removed. The worker takes the shorter
// configuration without touching running lanes, so the engine would keep its GPU memory. A reservation of a benchmark keeps its lane.
func (o Operations) unloadModelLanes(ctx context.Context, s *session, models []string) {
	if s == nil || len(models) == 0 || !o.supports(s, "delete_lane") {
		return
	}
	type lane struct{ id, model string }
	var live []lane
	o.Registry.mu.Lock()
	var reported []laneTelemetry
	_ = json.Unmarshal(s.Runtime["lanes"], &reported)
	for _, l := range reported {
		if name := strings.TrimSpace(l.Model); l.ID != "" && slices.Contains(models, name) {
			live = append(live, lane{l.ID, name})
		}
	}
	o.Registry.mu.Unlock()
	for _, l := range live {
		call, cancel := context.WithTimeout(ctx, 30*time.Second)
		reply, err := o.sendUnload(call, s, l.id, "delete_lane", map[string]any{"lane_id": l.id, "expected_model": l.model},
			func() bool { return !o.Registry.benchmarkLaneHeld(s, l.id) })
		cancel()
		if err != nil || !reply.Success {
			log.Printf("worker %d could not stop lane %s of the removed model %q: %v %s", s.Provider, l.id, l.model, err, reply.Error)
		}
	}
}

// excludeDeletedModels records the models that a save removed from a node, so that the automatic sharing does not connect them
// again: the models of the stored configuration and the models that the worker announced without an entry.
func (o Operations) excludeDeletedModels(ctx context.Context, id int64, before NodeConfig, after []ConfigEntry, reported []string, user *int64) {
	entries, err := configEntries(before)
	if err != nil {
		return
	}
	names := deletedNames(entries, after, reported)
	// A model that the save connected again is no longer deleted.
	for _, entry := range after {
		if slices.IndexFunc(entries, func(e ConfigEntry) bool { return e.Model == entry.Model }) < 0 {
			if err := o.Store.liftExclusion(ctx, id, entry.Model); err != nil {
				log.Printf("forget the deleted model %q of provider %d: %v", entry.Model, id, err)
			}
		}
	}
	for _, name := range names {
		fresh, err := o.Store.excludeModel(ctx, id, name, user)
		if err != nil {
			log.Printf("record the deleted model %q of provider %d: %v", name, id, err)
			continue
		}
		if !fresh {
			continue
		}
		if err := o.Store.audit(ctx, "provider.model_deleted", id, user, map[string]any{"model": name}); err != nil {
			log.Printf("audit the deleted model %q of provider %d: %v", name, id, err)
		}
	}
}
