package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lib/pq"
	"io"
	"net/http"
	"slices"
)

type unorderableQueue int

func (n unorderableQueue) Error() string {
	return fmt.Sprintf("a queue of %d cannot be ordered by priority alone", int(n))
}
func (d database) moveSession(ctx context.Context, id int64, move, actor string) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT id FROM agent_sessions WHERE status='queued' ORDER BY priority DESC,created_at,id FOR UPDATE")
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, key)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	current := slices.Index(ids, id)
	if current < 0 {
		return sql.ErrNoRows
	}
	var wanted int
	switch move {
	case "first":
		wanted = 0
	case "up":
		wanted = max(0, current-1)
	case "down":
		wanted = min(len(ids)-1, current+1)
	default:
		return errArguments
	}
	if current == wanted {
		return nil
	}
	if len(ids) > 100 {
		return unorderableQueue(len(ids))
	}
	ids = slices.Delete(ids, current, current+1)
	ids = slices.Insert(ids, wanted, id)
	_, err = tx.ExecContext(ctx, `UPDATE agent_sessions s SET priority=greatest(0,100-ordered.rank*$2::int),priority_reason=CASE WHEN s.id=$3 THEN $4 ELSE priority_reason END
 FROM unnest($1::bigint[]) WITH ORDINALITY AS ordered(id,rank) WHERE s.id=ordered.id AND s.status='queued'`, pq.Array(ids), max(1, 100/(len(ids)+1)), id, "moved in the queue by "+actor)
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (a *agentAPI) moveSession(w http.ResponseWriter, r *http.Request, id int64, actor string) {
	var input struct {
		Move string `json:"move"`
	}
	dec := json.NewDecoder(r.Body)
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || (input.Move != "up" && input.Move != "down" && input.Move != "first") {
		reject(w, 422, "Invalid queue move")
		return
	}
	if actor == "" {
		actor = "an operator"
	}
	err := a.store.moveSession(r.Context(), id, input.Move, actor)
	var full unorderableQueue
	switch {
	case errors.Is(err, sql.ErrNoRows):
		reject(w, 409, "Only a queued session can be moved in the queue")
	case errors.As(err, &full):
		reject(w, 400, err.Error())
	case err != nil:
		http.Error(w, "Internal Server Error", 500)
	default:
		a.sessionList(w, r, &id)
	}
}
