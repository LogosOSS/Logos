package main

import (
	"context"
	"database/sql"
	"encoding/json"
)

func terminalStatus(status string) bool {
	next, ok := transitions[status]
	return ok && len(next) == 0
}

// The event stream ends when it sees a terminal session. Commit the last
// events with the transition so the stream cannot end before they appear.
func recordCompletion(ctx context.Context, tx *sql.Tx, id int64, status string, fields map[string]any) error {
	payload := map[string]any{"status": status}
	if status == "cancelled" {
		if reason, ok := fields["error"].(string); ok && reason != "" {
			payload["reason"] = reason
		}
	} else {
		payload["exit_code"], payload["error"] = fields["exit_code"], fields["error"]
	}
	if err := insertCompletionEvent(ctx, tx, id, "status", payload); err != nil {
		return err
	}
	if url, _ := fields["pr_url"].(string); status != "cancelled" && url != "" {
		return insertCompletionEvent(ctx, tx, id, "pull_request", map[string]any{"url": url})
	}
	return nil
}

// Workers also send these events separately. Keep distinct review replies,
// logs and intermediate status messages even if they have the same URL.
func completionEvent(kind string, payload map[string]any) bool {
	switch kind {
	case "status":
		status, _ := payload["status"].(string)
		return terminalStatus(status)
	case "pull_request":
		url, _ := payload["url"].(string)
		return len(payload) == 1 && url != ""
	}
	return false
}

// Both callers hold the session row lock. A retry from an older worker can
// supply a missing event after an upgrade without duplicating an existing one.
func insertCompletionEvent(ctx context.Context, tx *sql.Tx, id int64, kind string, payload map[string]any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return errArguments
	}
	// Some workers replay only the status. Keep the richer stored payload.
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_events(session_id,ts,kind,payload)
		SELECT $1::bigint,clock_timestamp(),$2::text,$3::jsonb
		WHERE NOT EXISTS (
			SELECT FROM agent_events WHERE session_id=$1 AND kind=$2
			AND (payload=$3::jsonb OR ($2='status' AND payload @> $3::jsonb))
		)`, id, kind, string(data))
	return err
}
