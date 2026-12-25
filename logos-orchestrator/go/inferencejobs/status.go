package inferencejobs

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

func (a *API) poll(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.EscapedPath(), "%") {
		identity.PublicError(w, 404, "Not found")
		return
	}
	key, ok := a.auth.Authenticate(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 32)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		publicJSON(w, 422, map[string]any{"error": map[string]string{"type": "invalid_request_error", "param": "job_id", "message": "Input should be a valid integer, unable to parse string as an integer"}})
		return
	}
	if err != nil || id < 1 {
		identity.PublicError(w, 404, "Job not found")
		return
	}
	var owner, team sql.NullInt64
	var status string
	var result []byte
	var failure sql.NullString
	var created, updated time.Time
	err = a.db.QueryRowContext(r.Context(), `SELECT api_key_id,team_id,status,
 CASE WHEN api_key_id=$2 AND team_id IS NOT DISTINCT FROM $3::integer THEN result_payload END,
 CASE WHEN api_key_id=$2 AND team_id IS NOT DISTINCT FROM $3::integer THEN error_message END,
 created_at,updated_at FROM jobs WHERE id=$1`, id, key.ID, key.Team).Scan(&owner, &team, &status, &result, &failure, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		identity.PublicError(w, 404, "Job not found")
		return
	}
	if err != nil {
		identity.PublicError(w, 503, "Jobs database unavailable")
		return
	}
	if !owner.Valid || owner.Int64 != int64(key.ID) {
		identity.PublicError(w, 403, "Not authorized to access this job")
		return
	}
	if team.Valid != (key.Team != nil) || key.Team != nil && team.Int64 != int64(*key.Team) {
		identity.PublicError(w, 403, "Job belongs to a different team.")
		return
	}
	out := map[string]any{"job_id": id, "team_id": key.Team, "status": status, "created_at": created, "updated_at": updated, "result": nil, "error": nil}
	code := 200
	if status == "success" && len(result) > 0 {
		out["result"] = json.RawMessage(result)
		var record struct {
			Status int `json:"status_code"`
			Data   any `json:"data"`
		}
		if json.Unmarshal(result, &record) == nil && record.Status >= 400 && record.Status <= 599 {
			out["result"] = nil
			code, out["error"] = protocols.NormalizeError(record.Status, record.Data)
		}
	} else if status == "failed" && failure.String != "" {
		code, out["error"] = protocols.NormalizeError(500, failure.String)
	}
	publicJSON(w, code, out)
}
