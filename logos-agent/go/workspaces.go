package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type workspace struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	BaseBranch string    `json:"base_branch"`
	Volume     string    `json:"volume_name"`
	CreatedBy  string    `json:"created_by"`
	CreatedAt  time.Time `json:"created_at"`
	Active     int64     `json:"active_sessions"`
}

func freshVolume() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("logos_agent_ws_%x", id)
}
func (d database) workspaces(ctx context.Context) ([]workspace, error) {
	rows, err := d.QueryContext(ctx, `SELECT w.id,w.name,w.base_branch,w.volume_name,w.created_by,w.created_at,
	count(s.id) FILTER(WHERE s.status IN ('queued','starting','running','paused','finalizing'))
	FROM agent_workspaces w LEFT JOIN agent_sessions s ON s.workspace_id=w.id
	WHERE w.archived_at IS NULL GROUP BY w.id ORDER BY w.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []workspace{}
	for rows.Next() {
		var w workspace
		if err := rows.Scan(&w.ID, &w.Name, &w.BaseBranch, &w.Volume, &w.CreatedBy, &w.CreatedAt, &w.Active); err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	return result, rows.Err()
}
func (d database) createWorkspace(ctx context.Context, name, branch, by string) (workspace, error) {
	var w workspace
	err := d.QueryRowContext(ctx, `INSERT INTO agent_workspaces(name,base_branch,volume_name,created_by,ephemeral) VALUES($1,$2,$3,$4,false)
		ON CONFLICT(name) DO UPDATE SET archived_at=NULL,base_branch=EXCLUDED.base_branch,ephemeral=false WHERE agent_workspaces.archived_at IS NOT NULL
		RETURNING id,name,base_branch,volume_name,created_by,created_at`, name, branch, freshVolume(), by).Scan(&w.ID, &w.Name, &w.BaseBranch, &w.Volume, &w.CreatedBy, &w.CreatedAt)
	return w, err
}

type busyWorkspace int64

func (n busyWorkspace) Error() string { return fmt.Sprintf("workspace has %d active session(s)", n) }
func queueCleanup(ctx context.Context, tx *sql.Tx, name, volume string) error {
	suffix, ok := strings.CutPrefix(volume, "logos_agent_ws_")
	if !ok {
		suffix = name
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO agent_worker_cleanup(volume_name,cache_name) VALUES($1,$2) ON CONFLICT(volume_name) DO NOTHING", volume, "logos_agent_cache_"+suffix)
	return err
}
func (d database) deleteWorkspace(ctx context.Context, id int64) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var name, volume string
	if err := tx.QueryRowContext(ctx, "SELECT name,volume_name FROM agent_workspaces WHERE id=$1 FOR UPDATE", id).Scan(&name, &volume); err != nil {
		return err
	}
	var active int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_sessions WHERE workspace_id=$1 AND status IN ('queued','starting','running','paused','finalizing')`, id).Scan(&active); err != nil {
		return err
	}
	if active != 0 {
		return busyWorkspace(active)
	}
	if err := queueCleanup(ctx, tx, name, volume); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM agent_workspaces WHERE id=$1", id); err != nil {
		return err
	}
	return tx.Commit()
}

// Some records encode the array as JSON text. Decode one layer only
// for a list of strings. Keep malformed text opaque so the grant reader
// rejects it without breaking the list of other repositories.
const repositoryHostsSQL = `CASE
    WHEN jsonb_typeof(tr.agent_egress_hosts)='string'
         AND pg_input_is_valid(tr.agent_egress_hosts #>> '{}','jsonb')
    THEN (SELECT CASE WHEN jsonb_typeof(hosts)='array'
                      AND NOT jsonb_path_exists(hosts,'$[*] ? (@.type() != "string")')
                      THEN hosts ELSE tr.agent_egress_hosts END
          FROM (SELECT (tr.agent_egress_hosts #>> '{}')::jsonb AS hosts) decoded)
    ELSE coalesce(tr.agent_egress_hosts,'[]'::jsonb) END`

func (d database) repositories(ctx context.Context) (json.RawMessage, error) {
	var data json.RawMessage
	err := d.QueryRowContext(ctx, `SELECT coalesce(json_agg(r),'[]') FROM (SELECT id,team_id,repo_slug,coalesce(nullif(branch,''),'main') AS branch,verification_command,
	`+repositoryHostsSQL+` AS agent_egress_hosts,coalesce(agent_egress_unrestricted,false) AS agent_egress_unrestricted,
	coalesce(agent_may_comment,false) AS agent_may_comment FROM team_repositories tr WHERE agent_enabled ORDER BY id) r`).Scan(&data)
	return data, err
}

func workspaceSlug(input string) string {
	s := strings.Map(func(c rune) rune {
		if unicode.IsLetter(c) || unicode.IsNumber(c) || c == '_' || c == '-' {
			return c
		}
		return '-'
	}, strings.ToLower(strings.TrimSpace(input)))
	if strings.Trim(s, "-_") == "" {
		return ""
	}
	return s
}
func (a *agentAPI) workspaceRoutes(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	collection := path == "/workspaces"
	repos := path == "/repositories"
	key := strings.TrimPrefix(path, "/workspaces/")
	item := key != path && key != "" && !strings.Contains(key, "/")
	if !collection && !repos && !item {
		reject(w, 404, "Not Found")
		return
	}
	if !(collection && (r.Method == "GET" || r.Method == "POST") || repos && r.Method == "GET" || item && r.Method == "DELETE") {
		methods := "GET"
		if collection {
			methods = "GET, POST"
		} else if item {
			methods = "DELETE"
		}
		w.Header().Set("Allow", methods)
		reject(w, 405, "Method Not Allowed")
		return
	}
	p, ok := a.requireOperator(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	switch {
	case repos:
		rows, err := a.store.repositories(ctx)
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		respond(w, 200, rows)
	case item:
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			reject(w, 422, "Invalid workspace ID")
			return
		}
		err = a.store.deleteWorkspace(ctx, id)
		var busy busyWorkspace
		switch {
		case err == nil:
			w.WriteHeader(204)
		case errors.Is(err, sql.ErrNoRows):
			reject(w, 404, "Workspace not found")
		case errors.As(err, &busy):
			reject(w, 409, busy.Error())
		default:
			http.Error(w, "Internal Server Error", 500)
		}
	case r.Method == "POST":
		var input struct {
			Name   string  `json:"name"`
			Branch *string `json:"base_branch"`
		}
		fallback := "main"
		input.Branch = &fallback
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&input); err != nil || dec.Decode(new(any)) != io.EOF || !utf8.ValidString(input.Name) || utf8.RuneCountInString(input.Name) > 64 || input.Branch == nil || utf8.RuneCountInString(*input.Branch) > 128 {
			reject(w, 422, "Invalid workspace")
			return
		}
		name := workspaceSlug(input.Name)
		if name == "" {
			reject(w, 422, "name must contain at least one alphanumeric character")
			return
		}
		result, err := a.store.createWorkspace(ctx, name, *input.Branch, p.name)
		if errors.Is(err, sql.ErrNoRows) {
			reject(w, 409, fmt.Sprintf("workspace '%s' already exists", name))
			return
		}
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		respond(w, 201, result)
	default:
		rows, err := a.store.workspaces(ctx)
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		respond(w, 200, rows)
	}
}
