package worker

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/lib/pq"
)

type RemoteEntry struct {
	Provider int64
	ConfigID int64
	ConfigEntry
}

type configReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const readEntries = `SELECT provider_id, id, jsonb_build_object('model_name',model_name,'capability',capability,'overrides',overrides)
 FROM node_model_config `

func loadEntries(ctx context.Context, db configReader, query string, args ...any) ([]RemoteEntry, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []RemoteEntry
	for rows.Next() {
		var row RemoteEntry
		var raw []byte
		if err := rows.Scan(&row.Provider, &row.ConfigID, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &row.ConfigEntry); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (p Postgres) RemoteCodeEntries(ctx context.Context) ([]RemoteEntry, error) {
	return loadEntries(ctx, p.DB, readEntries+`WHERE EXISTS (
      SELECT FROM (VALUES (capability->'extra_args'),(overrides->'extra_args')) AS src(args)
      CROSS JOIN LATERAL jsonb_array_elements_text(CASE WHEN jsonb_typeof(src.args)='array' THEN src.args ELSE '[]'::jsonb END) arg
      WHERE arg ~ '^--trust[-_]remote[-_]code($|=)')
      ORDER BY provider_id,model_name`)
}

func (p Postgres) RemoteCodeRejections(ctx context.Context, names []string) (map[string]string, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT model_name,commit_hash FROM remote_code_rejection WHERE model_name=ANY($1)`, pq.Array(names))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var model, commit string
		if err := rows.Scan(&model, &commit); err != nil {
			return nil, err
		}
		result[model] = commit
	}
	return result, rows.Err()
}

// Preserve the submitted arguments separately from what the worker validates.
// Another admin can revoke an inherited approval before the save acquires its locks.
type ConfigPlan struct {
	Entries   []ConfigEntry
	revision  int64
	submitted []ConfigEntry
	old       map[string]ConfigEntry
	withdrawn map[string]string
}

// Workers validate each model separately. An unchanged entry with a missing
// code pin must not block repairs to other models. Save and sync still use
// the whole list, and the worker checks the pins again before each launch.
func (plan ConfigPlan) validationEntries(entries []ConfigEntry) []ConfigEntry {
	return slices.DeleteFunc(slices.Clone(entries), func(entry ConfigEntry) bool {
		return len(entry.pinErrors()) != 0 && reflect.DeepEqual(entry, plan.old[entry.Model])
	})
}

func newConfigPlan(stored NodeConfig, entries []ConfigEntry) (ConfigPlan, []string, error) {
	plan := ConfigPlan{revision: stored.Revision, submitted: entries, old: map[string]ConfigEntry{}, withdrawn: map[string]string{}}
	var previous []ConfigEntry
	if len(stored.Entries) > 0 {
		if err := json.Unmarshal(stored.Entries, &previous); err != nil {
			return plan, nil, err
		}
	}
	for _, entry := range previous {
		plan.old[entry.Model] = entry
	}
	if problems := validateOperatorEntries(plan.validationEntries(entries)); len(problems) > 0 {
		return plan, problems, nil
	}
	var issues []string
	for _, entry := range entries {
		before := plan.old[entry.Model]
		if !entry.argumentsChanged(before) {
			continue
		}
		for _, problem := range entry.pinErrors() {
			issues = append(issues, entry.Model+": extra_args: "+problem)
		}
		if before.allowsRemoteCode() && (!entry.allowsRemoteCode() || entry.pinnedCommit() != before.pinnedCommit()) {
			plan.withdrawn[entry.Model] = before.pinnedCommit()
		}
	}
	return plan, issues, nil
}

func (plan ConfigPlan) carry(other []RemoteEntry) []ConfigEntry {
	approved := map[string]string{}
	for _, entry := range other {
		if commit := entry.pinnedCommit(); commit != "" {
			approved[entry.Model] = commit
		}
	}
	entries := slices.Clone(plan.submitted)
	for i, entry := range entries {
		_, withdrawn := plan.withdrawn[entry.Model]
		if commit := approved[entry.Model]; commit != "" && !withdrawn && !entry.allowsRemoteCode() {
			entries[i], _ = entry.approve(commit, "")
		}
	}
	return entries
}

func (plan ConfigPlan) spread(other []RemoteEntry) []RemoteEntry {
	allowed := map[string]string{}
	for _, entry := range plan.Entries {
		if commit := entry.pinnedCommit(); commit != "" {
			allowed[entry.Model] = commit
		}
	}
	var changes []RemoteEntry
	for _, entry := range other {
		before, withdrawn := plan.withdrawn[entry.Model]
		movedFrom := ""
		if before == entry.pinnedCommit() {
			movedFrom = before
		}
		var changed bool
		if withdrawn {
			entry.ConfigEntry, changed = entry.withdraw(before)
		}
		if commit := allowed[entry.Model]; commit != "" {
			// A replacement is atomic. If a peer has a different explicit
			// revision, keep its settings and pending review intact.
			entry.ConfigEntry, changed = entry.approve(commit, movedFrom)
		}
		if changed {
			changes = append(changes, entry)
		}
	}
	return changes
}

func modelList(entries []ConfigEntry) []string {
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Model
	}
	return names
}

func otherEntries(ctx context.Context, db configReader, id int64, names []string) ([]RemoteEntry, error) {
	if len(names) == 0 {
		return nil, nil
	}
	return loadEntries(ctx, db, readEntries+`WHERE provider_id<>$1 AND model_name=ANY($2) ORDER BY provider_id,position,id`, id, pq.Array(names))
}

func (p Postgres) PrepareConfig(ctx context.Context, id int64, stored NodeConfig, entries []ConfigEntry) (ConfigPlan, []string, error) {
	plan, problems, err := newConfigPlan(stored, entries)
	if err != nil || len(problems) > 0 {
		return plan, problems, err
	}
	other, err := otherEntries(ctx, p.DB, id, modelList(entries))
	if err != nil {
		return plan, nil, err
	}
	plan.Entries = plan.carry(other)
	return plan, nil, nil
}

// Saves, imports and deletions acquire the state rows in provider order
// before touching any model rows, including those on disconnected workers.
func lockConfigStates(ctx context.Context, tx *sql.Tx, id int64, names []string) error {
	if id != 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO node_config_state(provider_id) VALUES($1) ON CONFLICT DO NOTHING`, id); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `SELECT provider_id FROM node_config_state
        WHERE provider_id=$1 OR provider_id IN (SELECT provider_id FROM node_model_config WHERE model_name=ANY($2))
        ORDER BY provider_id FOR UPDATE`, id, pq.Array(names))
	return err
}

func insertEntries(ctx context.Context, tx *sql.Tx, id int64, entries []ConfigEntry, source string, user *int64) error {
	if len(entries) == 0 {
		return nil
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	// Preserve the row identity used by admin notifications, and the source
	// and audit fields of settings that another model's edit left unchanged.
	_, err = tx.ExecContext(ctx, `INSERT INTO node_model_config AS saved(provider_id,model_name,position,capability,overrides,source,updated_by)
        SELECT $1,entry->>'model_name',idx-1,entry->'capability',entry->'overrides',$3,(SELECT id FROM users WHERE id=$4)
        FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY AS rows(entry,idx)
        ON CONFLICT (provider_id,model_name) DO UPDATE SET
            position=excluded.position, capability=excluded.capability, overrides=excluded.overrides,
            source=excluded.source, updated_by=excluded.updated_by, updated_at=CURRENT_TIMESTAMP
        WHERE (saved.position,saved.capability,saved.overrides)
           IS DISTINCT FROM (excluded.position,excluded.capability,excluded.overrides)`, id, string(raw), source, user)
	return err
}

func bumpConfigurations(ctx context.Context, tx *sql.Tx, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE node_config_state SET config_revision=config_revision+1 WHERE provider_id=ANY($1)`, pq.Array(ids))
	return err
}

func updateEntries(ctx context.Context, tx *sql.Tx, changes []RemoteEntry, user *int64) ([]int64, error) {
	var ids []int64
	for _, entry := range changes {
		raw, err := json.Marshal(entry.ConfigEntry)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE node_model_config SET capability=$3::jsonb->'capability',overrides=$3::jsonb->'overrides',
            updated_by=(SELECT id FROM users WHERE id=$4),updated_at=CURRENT_TIMESTAMP WHERE provider_id=$1 AND model_name=$2`, entry.Provider, entry.Model, string(raw), user)
		if err != nil {
			return nil, err
		}
		ids = append(ids, entry.Provider)
	}
	// otherEntries is ordered by provider.
	ids = slices.Compact(ids)
	return ids, bumpConfigurations(ctx, tx, ids)
}

type ConfigEffects struct {
	provider int64
	saved    []string
	config   []int64
	profiles []int64
	resolve  []coldKey
}

// Clear only a missing-approval verdict. Other reasons still require deliberate retries.
func (effects *ConfigEffects) approve(ctx context.Context, tx *sql.Tx, id int64, model string) error {
	rev, err := clearUnsupportedRevision(ctx, tx, id, model, remoteCodeReason)
	if err != nil {
		return err
	}
	if rev != nil {
		effects.profiles = append(effects.profiles, id)
	}
	effects.resolve = append(effects.resolve, coldKey{id, model})
	return nil
}

func (plan ConfigPlan) applyApprovals(ctx context.Context, tx *sql.Tx, id int64, changes []RemoteEntry, effects *ConfigEffects) error {
	removed := maps.Clone(plan.old)
	for _, entry := range plan.Entries {
		delete(removed, entry.Model)
		old := plan.old[entry.Model]
		if old.pinnedCommit() != entry.pinnedCommit() || old.allowsRemoteCode() && !entry.allowsRemoteCode() {
			changes = append(changes, RemoteEntry{Provider: id, ConfigEntry: entry})
		}
	}
	slices.SortFunc(changes, func(a, b RemoteEntry) int {
		if a.Provider != b.Provider {
			return cmp.Compare(a.Provider, b.Provider)
		}
		return cmp.Compare(a.Model, b.Model)
	})
	for _, entry := range changes {
		if !entry.allowsRemoteCode() {
			// Removing trust resolves the settings notice without clearing a calibration verdict.
			effects.resolve = append(effects.resolve, coldKey{entry.Provider, entry.Model})
			continue
		}
		if err := effects.approve(ctx, tx, entry.Provider, entry.Model); err != nil {
			return err
		}
	}
	for model := range removed {
		effects.resolve = append(effects.resolve, coldKey{id, model})
	}
	for model, commit := range plan.withdrawn {
		if commit != "" {
			effects.resolve = append(effects.resolve, coldKey{model: model})
		}
	}
	return nil
}

func (p Postgres) SaveConfig(ctx context.Context, id, expected int64, user *int64, plan ConfigPlan) (int64, bool, ConfigEffects, error) {
	var effects ConfigEffects
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, effects, err
	}
	defer tx.Rollback()
	names := modelList(plan.Entries)
	if err = lockConfigStates(ctx, tx, id, names); err != nil {
		return 0, false, effects, err
	}
	var rev int64
	err = tx.QueryRowContext(ctx, `SELECT config_revision FROM node_config_state WHERE provider_id=$1`, id).Scan(&rev)
	if err != nil || rev != expected || rev != plan.revision {
		return rev, false, effects, err
	}
	other, err := otherEntries(ctx, tx, id, names)
	if err != nil || !reflect.DeepEqual(plan.carry(other), plan.Entries) {
		return rev, false, effects, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE node_config_state SET config_revision=config_revision+1,yaml_imported_at=coalesce(yaml_imported_at,CURRENT_TIMESTAMP) WHERE provider_id=$1`, id); err != nil {
		return 0, false, effects, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM node_model_config WHERE provider_id=$1 AND NOT (model_name=ANY($2))`, id, pq.Array(names)); err != nil {
		return 0, false, effects, err
	}
	if err = insertEntries(ctx, tx, id, plan.Entries, "ui", user); err != nil {
		return 0, false, effects, err
	}
	changes := plan.spread(other)
	effects.config, err = updateEntries(ctx, tx, changes, user)
	if err != nil {
		return 0, false, effects, err
	}
	if err = plan.applyApprovals(ctx, tx, id, changes, &effects); err != nil {
		return 0, false, effects, err
	}
	if err = tx.Commit(); err != nil {
		return 0, false, ConfigEffects{}, err
	}
	effects.provider, effects.saved = id, names
	return rev + 1, true, effects, nil
}

func (o Operations) applyConfigEffects(ctx context.Context, effects ConfigEffects) {
	r := o.Registry
	if r == nil {
		return
	}
	r.mu.Lock()
	if s := r.sessions[effects.provider]; s != nil {
		for _, name := range effects.saved {
			delete(s.deletedModels, name)
		}
	}
	r.mu.Unlock()
	for _, id := range effects.config {
		if s, ok := o.opSession(id); ok && r.Config != nil {
			r.refresh(s, "sync_node_config")
		}
	}
	for _, id := range slices.Compact(effects.profiles) {
		o.refreshModels(id)
	}
	for _, key := range effects.resolve {
		r.clearRemoteNotice(key)
		if r.ResolveRemoteCode != nil {
			r.ResolveRemoteCode(ctx, key.provider, key.model)
		}
	}
}
