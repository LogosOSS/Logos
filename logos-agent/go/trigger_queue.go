package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

type triggerUrgency struct {
	value   int
	reason  string
	refused bool
}

func priorityOf(kind string, labels []struct{ Name string }) triggerUrgency {
	base, known := map[string]int{"review": 80, "comment": 70, "takeover": 60, "issue": 50}[kind]
	if !known {
		base = 50
	}
	names := map[string]bool{}
	for _, item := range labels {
		names[strings.ToLower(strings.TrimSpace(item.Name))] = true
	}
	for _, s := range []string{"blocked", "wontfix", "invalid", "duplicate", "stale"} {
		if names[s] {
			return triggerUrgency{base, "labelled " + s, true}
		}
	}
	result := triggerUrgency{base, kind + " work", false}
	for _, p := range []struct {
		name   string
		delta  int
		reason string
	}{{"security fix", 40, "a security fix"}, {"security", 40, "a security fix"}, {"critical", 35, "labelled critical"}, {"urgent", 30, "labelled urgent"}, {"deployment-error", 30, "a broken deployment"}, {"bug", 20, "a bug"}, {"enhancement", 0, "an enhancement"}, {"documentation", -10, "documentation"}, {"question", -10, "a question"}, {"good first issue", -15, "a good first issue"}} {
		if names[p.name] {
			result.value = min(100, max(0, base+p.delta))
			result.reason += " on " + p.reason
			break
		}
	}
	return result
}

var dashWords = regexp.MustCompile(`[^a-z0-9]+`)

func queueWorkspaceName(kind string, number int64, title string) string {
	base := fmt.Sprintf("%s-%d", kind, number)
	words := strings.FieldsFunc(dashWords.ReplaceAllString(strings.ToLower(title), "-"), func(r rune) bool { return r == '-' })
	tail := strings.Join(words[:min(5, len(words))], "-")
	tail = strings.Trim(tail[:min(len(tail), 40)], "-")
	if tail != "" {
		base += "-" + tail
	}
	return base
}

type triggerCandidate struct {
	kind, ref, title, workspace, branch, readRef, reply, reaction, task string
	urgency                                                             triggerUrgency
	noPush, deferred                                                    bool
}

func (d database) codingRepositories(ctx context.Context) ([]codingRepository, error) {
	rows, err := d.QueryContext(ctx, "SELECT id,repo_slug,repo_url,coalesce(nullif(branch,''),'main'),verification_command,agent_instructions FROM team_repositories WHERE agent_enabled ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []codingRepository
	for rows.Next() {
		var r codingRepository
		if err := rows.Scan(&r.ID, &r.Slug, &r.URL, &r.Base, &r.Verify, &r.Instructions); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (d database) commentWindow(ctx context.Context, r codingRepository, now time.Time) time.Time {
	var mark *time.Time
	var err error
	if r.ID == nil {
		err = d.QueryRowContext(ctx, "SELECT comments_scanned_at FROM agent_controls WHERE id=1").Scan(&mark)
	} else {
		err = d.QueryRowContext(ctx, "SELECT agent_comments_scanned_at FROM team_repositories WHERE id=$1", r.ID).Scan(&mark)
	}
	if err != nil || mark == nil {
		return now.Add(-24 * time.Hour)
	}
	floor := now.AddDate(0, 0, -7)
	if mark.Before(floor) {
		return floor
	}
	return *mark
}
func (d database) recordWindow(ctx context.Context, r codingRepository, now time.Time) error {
	if r.ID != nil {
		_, err := d.ExecContext(ctx, "UPDATE team_repositories SET agent_comments_scanned_at=greatest(agent_comments_scanned_at,$2) WHERE id=$1 AND agent_enabled AND lower(repo_slug)=lower($3)", r.ID, now, r.Slug)
		return err
	}
	_, err := d.ExecContext(ctx, "INSERT INTO agent_controls(id,comments_scanned_at,updated_at) VALUES(1,$1,now()) ON CONFLICT(id) DO UPDATE SET comments_scanned_at=greatest(agent_controls.comments_scanned_at,EXCLUDED.comments_scanned_at)", now)
	return err
}

const handledRefsQuery = `SELECT trigger_ref FROM agent_sessions WHERE trigger_ref=ANY($1) GROUP BY trigger_ref HAVING bool_or(status<>'failed' OR started_at IS NOT NULL) OR count(*)>=3`

func (d database) handled(ctx context.Context, refs []string) (map[string]bool, error) {
	known := map[string]bool{}
	if len(refs) == 0 {
		return known, nil
	}
	rows, err := d.QueryContext(ctx, handledRefsQuery, pq.Array(refs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		known[ref] = true
	}
	return known, rows.Err()
}
func configuredInt(name string, fallback int) int {
	n, err := strconv.Atoi(setting(name, strconv.Itoa(fallback)))
	if err != nil {
		return fallback
	}
	return n
}
func (r codingRepository) prefix() string {
	if r.ID == nil {
		return ""
	}
	digest := sha256.Sum256([]byte(strings.ToLower(r.Slug)))
	return fmt.Sprintf("repo-%x-", digest[:6])
}

func reserveTriggerWorkspace(ctx context.Context, tx *sql.Tx, r codingRepository, base, preferred string) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT w.id,w.name,w.base_branch,EXISTS(SELECT 1 FROM agent_sessions s WHERE s.workspace_id=w.id AND s.status IN ('queued','starting','running','paused','finalizing'))
	FROM agent_workspaces w WHERE w.archived_at IS NULL ORDER BY w.created_at DESC`)
	if err != nil {
		return 0, err
	}
	prefix := r.prefix()
	names := map[string]bool{}
	count := 0
	var same, free int64
	for rows.Next() {
		var id int64
		var name, branch string
		var busy bool
		if err := rows.Scan(&id, &name, &branch, &busy); err != nil {
			rows.Close()
			return 0, err
		}
		count++
		names[strings.TrimPrefix(name, prefix)] = true
		if busy || prefix == "" && strings.HasPrefix(name, "repo-") || prefix != "" && !strings.HasPrefix(name, prefix) {
			continue
		}
		if free == 0 {
			free = id
		}
		if same == 0 && branch == base {
			same = id
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	worker, err := loadRunner(ctx, tx)
	if err != nil {
		return 0, err
	}
	parallel := triggerCeiling(persistedControls{}, worker)
	queue := configuredInt("LOGOS_AGENT_MAX_QUEUE_WORKSPACES", 0)
	if queue <= 0 {
		queue = parallel * 5
	} else {
		queue = max(queue, parallel)
	}
	id := same
	if id == 0 && count >= parallel {
		id = free
	}
	if id != 0 {
		// A manual queue operation can select this workspace during discovery.
		// Retake its row lock and check it remains idle before moving a checkout.
		if err := tx.QueryRowContext(ctx, "SELECT id FROM agent_workspaces WHERE id=$1 AND archived_at IS NULL FOR UPDATE", id).Scan(&id); err != nil {
			return 0, err
		}
		var busy bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent_sessions WHERE workspace_id=$1 AND status IN ('queued','starting','running','paused','finalizing'))", id).Scan(&busy); err != nil {
			return 0, err
		}
		if busy {
			return 0, nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE agent_workspaces SET base_branch=$2 WHERE id=$1 AND base_branch IS DISTINCT FROM $2", id, base); err != nil {
			return 0, err
		}
		if preferred != "" {
			// A conflicting name only prevents relabeling this idle checkout.
			// Use a savepoint so a concurrent uniqueness conflict leaves the
			// enclosing trigger reservation usable.
			if _, err := tx.ExecContext(ctx, "SAVEPOINT rename_idle_workspace"); err != nil {
				return 0, err
			}
			_, err := tx.ExecContext(ctx, `UPDATE agent_workspaces w SET name=$2 WHERE id=$1
				AND created_by='logos-agent (trigger)' AND name<>$2
				AND NOT EXISTS(SELECT FROM agent_workspaces WHERE name=$2)`, id, prefix+preferred)
			if err != nil {
				var conflict *pq.Error
				if !errors.As(err, &conflict) || conflict.Code != "23505" {
					return 0, err
				}
				if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT rename_idle_workspace"); err != nil {
					return 0, err
				}
			}
			if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT rename_idle_workspace"); err != nil {
				return 0, err
			}
		}
		return id, nil
	}
	if count >= queue {
		return 0, nil
	}
	if preferred == "" {
		for n := 1; ; n++ {
			preferred = fmt.Sprintf("auto-%d", n)
			if !names[preferred] {
				break
			}
		}
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO agent_workspaces(name,base_branch,volume_name,created_by,ephemeral) VALUES($1,$2,$3,'logos-agent (trigger)',true)
	 ON CONFLICT(name) DO UPDATE SET archived_at=NULL,base_branch=EXCLUDED.base_branch,ephemeral=true WHERE agent_workspaces.archived_at IS NOT NULL RETURNING id`, prefix+preferred, base, freshVolume()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (d database) queueTrigger(ctx context.Context, r codingRepository, c triggerCandidate, selected selection) (int64, error) {
	if c.deferred || c.urgency.refused || c.ref == "" {
		return 0, nil
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Serialize the bounded queue pool and durable event identity across Core replicas.
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext('logos-agent:repository-trigger-queue'))"); err != nil {
		return 0, err
	}
	var handled bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS("+handledRefsQuery+")", pq.Array([]string{c.ref})).Scan(&handled); err != nil || handled {
		return 0, err
	}
	var slug, branch *string
	if r.ID != nil {
		var current codingRepository
		err = tx.QueryRowContext(ctx, "SELECT id,repo_slug,repo_url,coalesce(nullif(branch,''),'main'),verification_command,agent_instructions FROM team_repositories WHERE id=$1 AND agent_enabled FOR SHARE", r.ID).Scan(&current.ID, &current.Slug, &current.URL, &current.Base, &current.Verify, &current.Instructions)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if !reflect.DeepEqual(r, current) {
			return 0, nil
		}
		slug, branch = &r.Slug, &r.Base
	}
	now, err := loadSelection(ctx, tx)
	if err != nil {
		return 0, err
	}
	if !reflect.DeepEqual(selected, now) {
		return 0, nil
	}
	if now.Mode == "cloud" {
		ok, err := compatiblePin(ctx, tx, now, r.ID, false)
		if err != nil || !ok {
			return 0, err
		}
	} else {
		now.ProviderID, now.ModelID, now.base = nil, nil, nil
	}
	base := c.branch
	if base == "" {
		base = c.readRef
	}
	if base == "" {
		base = r.Base
	}
	if base == "" {
		base = "main"
	}
	id, err := reserveTriggerWorkspace(ctx, tx, r, base, c.workspace)
	if err != nil || id == 0 {
		return 0, err
	}
	var session int64
	err = tx.QueryRowContext(ctx, `INSERT INTO agent_sessions(workspace_id,task,model,status,created_by,open_pull_request,deploy_to_dev,screenshot_paths,no_push,trigger_kind,trigger_ref,branch_name,reply_target,reaction_target,priority,priority_reason,repo_url,repo_slug,team_repository_id,verification_command,repo_base_branch,inference_provider_id,inference_model_id,inference_base_url,trigger_title)
	 VALUES($1,$2,$3,'queued','logos-agent (trigger)',$4,false,'[]',$5,$6,$7,nullif($8,''),nullif($9,''),nullif($10,''),$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,nullif($21,'')) RETURNING id`, id, c.task, now.Model, c.kind == "issue", c.noPush, c.kind, c.ref, c.branch, c.reply, c.reaction, c.urgency.value, c.urgency.reason, r.URL, slug, r.ID, r.Verify, branch, now.ProviderID, now.ModelID, now.base, c.title).Scan(&session)
	if err != nil {
		return 0, err
	}
	return session, tx.Commit()
}

// The fallback sizes the local trigger queue before the first heartbeat.
// Actual admission always requires the worker's memory budget.
func triggerCeiling(state persistedControls, worker *runnerStatus) int {
	ceiling := 10
	if worker != nil {
		memory := *worker.Limits.SessionMemory
		if state.Memory != nil {
			memory = int(*state.Memory)
		}
		ceiling = *worker.Limits.Budget / memory
	}
	if state.Parallel != nil {
		ceiling = min(ceiling, int(*state.Parallel))
	}
	return max(0, ceiling)
}

func (a *agentAPI) pollRepositories(ctx context.Context, d database, now time.Time) (int, error) {
	primary := codingRepository{Slug: setting("LOGOS_AGENT_REPO_SLUG", "LogosOSS/Logos"), Base: "main"}
	queued, passErr := a.pollRepository(ctx, d, primary, now)
	linked, err := d.codingRepositories(ctx)
	if err != nil {
		return queued, err
	}
	seen := map[string]bool{strings.ToLower(primary.Slug): true}
	for _, repo := range linked {
		key := strings.ToLower(repo.Slug)
		if seen[key] {
			continue
		}
		seen[key] = true
		n, err := a.pollRepository(ctx, d, repo, now)
		queued += n
		if err != nil {
			passErr = err
		}
		if ctx.Err() != nil {
			return queued, ctx.Err()
		}
	}
	return queued, passErr
}
func (a *agentAPI) pollRepository(ctx context.Context, d database, repo codingRepository, now time.Time) (int, error) {
	control, err := a.currentControls(ctx, nil, "")
	if err != nil {
		return 0, err
	}
	worker, err := d.runner(ctx)
	if err != nil {
		return 0, err
	}
	quota := triggerCeiling(control, worker)
	room := int(^uint(0) >> 1)
	if control.Mode != "paused" && control.Mode != "draining" && quota > 0 {
		active, err := d.activeTriggers(ctx)
		if err != nil {
			return 0, err
		}
		room = quota - active
		if room <= 0 {
			return 0, nil
		}
	}
	p := newGitPoll(&a.github, repo)
	cs, err := p.candidates(ctx, d.commentWindow(ctx, repo, now), a.currentInstructions(ctx, false).House)
	if err != nil {
		return 0, err
	}
	refs := make([]string, 0, len(cs))
	for i := range cs {
		if repo.ID != nil {
			cs[i].ref = "repo:" + strings.ToLower(repo.Slug) + ":" + cs[i].ref
		}
		refs = append(refs, cs[i].ref)
	}
	slices.SortStableFunc(cs, func(x, y triggerCandidate) int { return y.urgency.value - x.urgency.value })
	handled, err := d.handled(ctx, refs)
	if err != nil {
		return 0, err
	}
	queued := 0
	deferred := false
	for _, c := range cs {
		if handled[c.ref] {
			continue
		}
		if c.deferred || c.urgency.refused || room == 0 {
			deferred = true
			continue
		}
		selected, err := d.automationSelection(ctx)
		if err != nil {
			return queued, err
		}
		if selected == nil {
			deferred = true
			continue
		}
		id, err := d.queueTrigger(ctx, repo, c, *selected)
		if err != nil {
			return queued, err
		}
		if id == 0 {
			deferred = true
			continue
		}
		queued++
		room--
		p.acknowledge(ctx, c.reaction)
	}
	if !deferred {
		return queued, d.recordWindow(ctx, repo, now)
	}
	return queued, nil
}
