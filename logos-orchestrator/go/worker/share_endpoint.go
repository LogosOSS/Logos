package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/profiles"
)

type shareSource struct {
	Platform string
	Profile  profiles.Profile
}

type shareProvider struct {
	ID             int64
	Name, Platform string
	Reserved       bool
	// HasConfig is set if the node already has settings for the model. An entry without settings, as "Connect model" makes it, does not count.
	HasConfig bool
	// Calibration is the state of the model on the node: calibrated, outdated or not_calibrated.
	Calibration string
}

// shareSource reads the platform and the effective profile of a model on a node.
func (p Postgres) shareSource(ctx context.Context, id int64, model string) (shareSource, error) {
	var src shareSource
	err := p.DB.QueryRowContext(ctx, `SELECT coalesce(node_platform,'') FROM providers WHERE id=$1 AND provider_type='logosnode'`, id).Scan(&src.Platform)
	if err != nil {
		return src, err
	}
	loaded, err := (profiles.Store{DB: p.DB}).Load(ctx, id, []string{model})
	src.Profile = loaded[model]
	return src, err
}

// shareProviders lists the other worker nodes with the platform stored for them. Calibration stays empty: shareCalibrations reads it.
func (p Postgres) shareProviders(ctx context.Context, except int64, model string) ([]shareProvider, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT p.id,coalesce(p.name,''),coalesce(p.node_platform,''),p.reserved,
	EXISTS(SELECT 1 FROM node_model_config c WHERE c.provider_id=p.id AND c.model_name=$2 AND (c.capability<>'{}'::jsonb OR c.overrides<>'{}'::jsonb))
	FROM providers p WHERE p.provider_type='logosnode' AND p.id<>$1 ORDER BY p.id`, except, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []shareProvider
	for rows.Next() {
		var v shareProvider
		if err = rows.Scan(&v.ID, &v.Name, &v.Platform, &v.Reserved, &v.HasConfig); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// shareCalibrations reads the state of the calibration of a model on each of the nodes. Only the list that an admin opens needs it.
func (p Postgres) shareCalibrations(ctx context.Context, model string, ids []int64) (map[int64]string, error) {
	out := map[int64]string{}
	for _, id := range ids {
		loaded, err := (profiles.Store{DB: p.DB}).Load(ctx, id, []string{model})
		if err != nil {
			return nil, err
		}
		out[id] = calibrationOf(loaded[model])
	}
	return out, nil
}

// shareStates reads what an admin decided for the target nodes of a model on a source node. A node that an admin removed
// from the model stays out for every source, until an admin adds it again.
func (p Postgres) shareStates(ctx context.Context, source int64, model string) (map[int64]string, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT target_provider_id,state,source_provider_id=$1 FROM node_model_shares
	WHERE model_name=$2 AND (source_provider_id=$1 OR state='excluded') ORDER BY source_provider_id=$1`, source, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var state string
		var own bool
		if err = rows.Scan(&id, &state, &own); err != nil {
			return nil, err
		}
		out[id] = state // the rows of this source come last and win
	}
	return out, rows.Err()
}

// audit writes an entry of the audit log. The webservice owns the table and its format. A nil user marks an action of Logos itself.
func (p Postgres) audit(ctx context.Context, action string, provider int64, user *int64, after map[string]any) error {
	raw, err := json.Marshal(after)
	if err != nil {
		return err
	}
	_, err = p.DB.ExecContext(ctx, `INSERT INTO audit_log(actor_user_id,actor_username,actor_role,action,target_type,target_id,before_state,after_state)
	SELECT u.id,u.username,u.role,$2,'provider',$3::text,'{}'::jsonb,$4::jsonb FROM (SELECT 1) one LEFT JOIN users u ON u.id=$1`, user, action, provider, string(raw))
	return err
}

// liftExclusion forgets that an admin deleted a model from a node, after the model was connected to the node again.
func (p Postgres) liftExclusion(ctx context.Context, node int64, model string) error {
	_, err := p.DB.ExecContext(ctx, `DELETE FROM node_model_shares WHERE source_provider_id=$1 AND target_provider_id=$1 AND model_name=$2`, node, model)
	return err
}

// excludeModel records that an admin deleted a model from a node: the automatic sharing leaves the node out for every source,
// and a node that took the configuration from a source is out of that sharing now. The row of the node itself holds the decision.
// It reports whether the model was not deleted from the node before.
func (p Postgres) excludeModel(ctx context.Context, node int64, model string, user *int64) (bool, error) {
	var known bool
	if err := p.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM node_model_shares WHERE source_provider_id=$1 AND target_provider_id=$1 AND model_name=$2)`, node, model).Scan(&known); err != nil {
		return false, err
	}
	if _, err := p.DB.ExecContext(ctx, `UPDATE node_model_shares SET state='excluded',updated_by=$3,updated_at=CURRENT_TIMESTAMP
	WHERE target_provider_id=$1 AND model_name=$2 AND state='shared'`, node, model, user); err != nil {
		return false, err
	}
	return !known, p.setShare(ctx, node, model, node, "excluded", user)
}

func (p Postgres) setShare(ctx context.Context, source int64, model string, target int64, state string, user *int64) error {
	_, err := p.DB.ExecContext(ctx, `INSERT INTO node_model_shares(source_provider_id,model_name,target_provider_id,state,updated_by) VALUES($1,$2,$3,$4,$5)
	ON CONFLICT(source_provider_id,model_name,target_provider_id) DO UPDATE SET state=EXCLUDED.state,updated_by=EXCLUDED.updated_by,updated_at=CURRENT_TIMESTAMP`, source, model, target, state, user)
	if err == nil && state == "shared" && source != target {
		err = p.liftExclusion(ctx, target, model)
	}
	return err
}

// poolMemory is the memory of the GPUs that a node pool selector allows: "" and "all" allow every GPU, "none" no GPU.
func poolMemory(gpus []map[string]any, selector string) []float64 {
	selector = strings.ToLower(strings.ReplaceAll(selector, " ", ""))
	every := selector == "" || selector == "all"
	allowed := map[int]bool{}
	if !every {
		for _, part := range strings.Split(selector, ",") {
			if n, err := strconv.Atoi(part); err == nil {
				allowed[n] = true
			}
		}
	}
	var out []float64
	for i, g := range gpus {
		index := i
		switch v := g["index"].(type) {
		case int:
			index = v
		case float64:
			index = int(v)
		}
		total, _ := g["total_mb"].(float64)
		if total > 0 && (every || allowed[index]) {
			out = append(out, total)
		}
	}
	return out
}

// Share states of a node in the list of a model. A node of another platform is not in the list.
const (
	shareStateShared    = "shared"    // the node took the configuration
	shareStatePending   = "pending"   // the automatic sharing takes the node when its worker can check it
	shareStateAvailable = "available" // an admin can add the node
	shareStateExcluded  = "excluded"  // an admin removed the node
)

func shareNodeState(row string, finding ShareFinding, p shareProvider) string {
	switch {
	case row == "shared":
		return shareStateShared
	case row == "excluded":
		return shareStateExcluded
	case (finding.Status == shareFits || finding.Status == shareUnknownHardware) && !p.Reserved && !p.HasConfig:
		return shareStatePending
	}
	return shareStateAvailable
}

// shareTargetOf is a node as the share check sees it: with the GPUs of its pool while its worker is connected.
func (o Operations) shareTargetOf(ctx context.Context, p shareProvider) shareTarget {
	target := shareTarget{Provider: p.ID, Name: p.Name, Platform: p.Platform}
	s, ok := o.opSession(p.ID)
	if !ok {
		return target
	}
	target.Online = true
	o.Registry.mu.Lock()
	gpus := gpuInsights(s.Runtime)
	o.Registry.mu.Unlock()
	selector := ""
	if settings, err := o.Store.Settings(ctx, p.ID); err == nil {
		_ = json.Unmarshal(settings.Settings["gpu_devices"], &selector)
	}
	target.GPUMB = poolMemory(gpus, selector)
	return target
}

type shareRequest struct {
	Provider *int64  `json:"provider_id"`
	Model    string  `json:"model"`
	Targets  []int64 `json:"targets"`
	Target   *int64  `json:"target"`
	User     *int64  `json:"user_id"`
	// Disconnect also deletes the configuration of the model on a node that took it, in the same request.
	Disconnect bool `json:"disconnect"`
}

func (o Operations) readShare(w http.ResponseWriter, q *http.Request) (shareRequest, bool) {
	var in shareRequest
	if !o.read(w, q, &in) {
		return in, false
	}
	in.Model = strings.TrimSpace(in.Model)
	if in.Provider == nil || in.Model == "" {
		writeJSON(w, 422, map[string]string{"detail": "Invalid provider ID or model"})
		return in, false
	}
	return in, true
}

func (o Operations) sourceProof(w http.ResponseWriter, ctx context.Context, id int64, model string) (shareProof, string, bool) {
	src, err := o.Store.shareSource(ctx, id, model)
	if errors.Is(err, sql.ErrNoRows) {
		opError(w, 404, fmt.Sprintf("Provider %d not found", id))
		return shareProof{}, "", false
	}
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return shareProof{}, "", false
	}
	proof, reason := shareProofFor(model, src.Platform, src.Profile)
	return proof, reason, true
}

// shares lists the nodes that share the configuration of a model with the source node, or could.
func (o Operations) shares(w http.ResponseWriter, q *http.Request) {
	in, ok := o.readShare(w, q)
	if !ok {
		return
	}
	id, ctx := *in.Provider, q.Context()
	proof, reason, ok := o.sourceProof(w, ctx, id, in.Model)
	if !ok {
		return
	}
	nodes := []map[string]any{}
	providers, err := o.Store.shareProviders(ctx, id, in.Model)
	states, err2 := o.Store.shareStates(ctx, id, in.Model)
	if err != nil || err2 != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	// A source whose calibration is outdated cannot give the model to new nodes. The nodes that already took it stay in the
	// list, so that the admin sees them and can update or remove them.
	var listed []shareProvider
	var taken []int64
	for _, p := range providers {
		if reason == "" || states[p.ID] == "shared" {
			listed = append(listed, p)
		}
		if states[p.ID] == "shared" {
			taken = append(taken, p.ID)
		}
	}
	calibrations, err := o.Store.shareCalibrations(ctx, in.Model, taken)
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	for _, p := range listed {
		target := o.shareTargetOf(ctx, p)
		finding := ShareFinding{Provider: p.ID, Name: p.Name, Status: shareFits}
		if reason == "" {
			finding = checkShare(proof, target)
			if finding.Status == shareOtherPlatform || finding.Status == shareUnknownPlatform {
				continue
			}
		}
		p.Calibration = calibrations[p.ID]
		nodes = append(nodes, map[string]any{"provider_id": p.ID, "name": p.Name, "online": target.Online, "state": shareNodeState(states[p.ID], finding, p),
			"status": finding.Status, "reason": finding.Reason, "reserved": p.Reserved, "has_own_config": p.HasConfig, "calibration": p.Calibration,
			"last_error": o.Registry.shareFailure(shareKey{id, in.Model, p.ID})})
	}
	writeJSON(w, 200, map[string]any{"provider_id": id, "model": in.Model, "proven": reason == "", "reason": reason,
		"proof": map[string]any{"platform": proof.Platform, "tensor_parallel_size": proof.TP, "kv_cache_mb": proof.KVMB}, "nodes": nodes})
}

// lockShares serializes the changes of who takes a configuration: the automatic sharing, an admin who adds, removes or updates
// nodes. A decision that was read before the lock may be out of date after it, so each holder reads it again inside.
func (o Operations) lockShares() (unlock func()) {
	if o.Registry == nil {
		return func() {}
	}
	o.Registry.shareApply.Lock()
	return o.Registry.shareApply.Unlock
}

// maxShareTargets is the most nodes that one request adds.
const maxShareTargets = 50

// shareAdd gives the configuration of a model to the target nodes. A node with too few GPUs is added too, with a warning in the list.
func (o Operations) shareAdd(w http.ResponseWriter, q *http.Request) {
	in, ok := o.readShare(w, q)
	if !ok {
		return
	}
	id, ctx := *in.Provider, q.Context()
	proof, reason, ok := o.sourceProof(w, ctx, id, in.Model)
	if !ok {
		return
	}
	if reason != "" {
		opError(w, 409, reason)
		return
	}
	if len(in.Targets) > maxShareTargets {
		opError(w, 422, fmt.Sprintf("At most %d nodes at a time.", maxShareTargets))
		return
	}
	providers, err := o.Store.shareProviders(ctx, id, in.Model)
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	results := []map[string]any{}
	for _, target := range in.Targets {
		result := map[string]any{"provider_id": target, "ok": false}
		var node *shareProvider
		for i := range providers {
			if providers[i].ID == target {
				node = &providers[i]
			}
		}
		var failure string
		switch {
		case node == nil:
			failure = "This node does not exist."
		case node.Platform == "" || node.Platform != proof.Platform:
			failure = "This node has another platform."
		default:
			unlock := o.lockShares()
			err := o.applyShare(ctx, id, in.Model, target, in.User, false)
			unlock()
			if errors.Is(err, ErrOffline) {
				failure = "The worker of this node is not connected."
			} else if err != nil {
				failure = err.Error()
			}
		}
		if failure == "" {
			result["ok"] = true
		} else {
			result["error"] = failure
		}
		results = append(results, result)
	}
	writeJSON(w, 200, map[string]any{"provider_id": id, "model": in.Model, "results": results})
}

// shareRemove removes a node from the sharing, and the automatic sharing leaves it out. With disconnect, a node that took the
// configuration also loses its configuration of the model: either both happen or the node stays as it was.
func (o Operations) shareRemove(w http.ResponseWriter, q *http.Request) {
	in, ok := o.readShare(w, q)
	if !ok {
		return
	}
	if in.Target == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid target ID"})
		return
	}
	ctx, source, target := q.Context(), *in.Provider, *in.Target
	providers, err := o.Store.shareProviders(ctx, source, in.Model)
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	if !slices.ContainsFunc(providers, func(p shareProvider) bool { return p.ID == target }) {
		opError(w, 404, "This node does not exist.")
		return
	}
	defer o.lockShares()()
	previous := ""
	if in.Disconnect {
		states, err := o.Store.shareStates(ctx, source, in.Model)
		if err != nil {
			opError(w, 503, "Provider database unavailable")
			return
		}
		previous = states[target]
	}
	disconnect := previous == "shared"
	if disconnect {
		if s, online := o.opSession(target); !online || !o.supports(s, "validate_node_config") || !o.supports(s, "sync_node_config") {
			opError(w, 409, "The worker of this node must be online to disconnect the model.")
			return
		}
	}
	// The node leaves the sharing first, so that the automatic sharing cannot give the configuration back meanwhile.
	if err := o.Store.setShare(ctx, source, in.Model, target, "excluded", in.User); err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	if disconnect {
		if err := o.removeModelConfig(ctx, target, in.Model, in.User); err != nil {
			if undo := o.Store.setShare(ctx, source, in.Model, target, previous, in.User); undo != nil {
				log.Printf("share remove: restore provider %d for %q: %v", target, in.Model, undo)
			}
			opError(w, 502, "The model could not be disconnected from the node: "+err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"provider_id": source, "model": in.Model, "target": target, "disconnected": disconnect})
}

// removeModelConfig deletes the stored configuration of a model on a node, as a save of the node configuration without the model
// does. The worker of the node validates the shorter list, so it must be connected.
func (o Operations) removeModelConfig(ctx context.Context, node int64, model string, user *int64) error {
	s, ok := o.opSession(node)
	if !ok || !o.supports(s, "validate_node_config") || !o.supports(s, "sync_node_config") {
		return ErrOffline
	}
	cfg, err := o.Store.Config(ctx, node)
	if err != nil {
		return fmt.Errorf("read the configuration of the node: %w", err)
	}
	entries, err := configEntries(cfg)
	if err != nil {
		return fmt.Errorf("read the configuration of the node: %w", err)
	}
	next := slices.DeleteFunc(slices.Clone(entries), func(e ConfigEntry) bool { return e.Model == model })
	plan, problems, err := o.Store.PrepareConfig(ctx, node, cfg, next)
	if err != nil {
		return fmt.Errorf("prepare the configuration of the node: %w", err)
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	reply, err := o.workerCommand(ctx, s, "validate_node_config", map[string]any{"entries": plan.validationEntries(plan.Entries)}, 30*time.Second)
	if err != nil {
		return fmt.Errorf("the worker could not validate the configuration: %w", err)
	}
	if !reply.Success {
		problems := reply.Errors
		if len(problems) == 0 {
			problems = strings.Split(reply.Error, "; ")
		}
		return errors.New(strings.Join(problems, "; "))
	}
	revision, saved, effects, err := o.Store.SaveConfig(ctx, node, cfg.Revision, user, plan)
	if err != nil {
		return fmt.Errorf("store the configuration of the node: %w", err)
	}
	if !saved {
		return fmt.Errorf("the configuration of the node changed meanwhile (revision %d)", revision)
	}
	_, _ = o.workerCommand(ctx, s, "sync_node_config", map[string]any{"revision": revision, "yaml_imported": true, "entries": plan.Entries}, 20*time.Second)
	o.applyConfigEffects(ctx, effects)
	o.excludeDeletedModels(ctx, node, cfg, plan.Entries, o.reportedModels(s), user)
	o.unloadModelLanes(ctx, s, []string{model})
	o.Registry.requestAutoShare(node)
	return nil
}

// shareApply gives the current configuration of a model to every node that took it before. The admin confirmed the update.
func (o Operations) shareApply(w http.ResponseWriter, q *http.Request) {
	in, ok := o.readShare(w, q)
	if !ok {
		return
	}
	id, ctx := *in.Provider, q.Context()
	defer o.lockShares()()
	states, err := o.Store.shareStates(ctx, id, in.Model)
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	targets := []int64{}
	for target, state := range states {
		if state == "shared" {
			targets = append(targets, target)
		}
	}
	slices.Sort(targets)
	results := []map[string]any{}
	for _, target := range targets {
		result := map[string]any{"provider_id": target, "ok": true}
		if err := o.applyShare(ctx, id, in.Model, target, in.User, false); errors.Is(err, ErrOffline) {
			result["ok"], result["error"] = false, "The worker of this node is not connected."
		} else if err != nil {
			result["ok"], result["error"] = false, err.Error()
		}
		results = append(results, result)
	}
	writeJSON(w, 200, map[string]any{"provider_id": id, "model": in.Model, "results": results})
}
