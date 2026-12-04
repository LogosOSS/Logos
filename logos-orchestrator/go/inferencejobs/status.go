package inferencejobs

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"logos.local/orchestrator/identity"
	"net/http"
	"strconv"
	"strings"
	"time"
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
			code, out["error"] = normalizeError(record.Status, record.Data)
		}
	} else if status == "failed" && failure.String != "" {
		code, out["error"] = normalizeError(500, failure.String)
	}
	publicJSON(w, code, out)
}

func normalizeError(code int, body any) (int, any) {
	var detail map[string]any
	var message string
	if obj, ok := body.(map[string]any); ok {
		if nested, ok := obj["error"].(map[string]any); ok {
			if text, ok := nested["message"].(string); ok {
				message = text
				detail = nested
			}
		}
		if detail == nil {
			if text, ok := obj["error"].(string); ok {
				message = text
			} else {
				raw, _ := json.Marshal(obj)
				message = string(raw)
			}
		}
	} else if text, ok := body.(string); ok {
		message = text
	} else if body != nil {
		raw, _ := json.Marshal(body)
		message = string(raw)
	}
	if detail == nil {
		text := []rune(message)
		if len(text) > 500 {
			message = string(text[:497]) + "..."
		}
		if message == "" {
			message = fmt.Sprintf("Upstream returned HTTP %d", code)
		}
		detail = map[string]any{"message": message}
	}
	if _, ok := detail["type"]; !ok {
		kind := "api_error"
		if code >= 400 && code < 500 {
			kind = "invalid_request_error"
		}
		switch code {
		case 401:
			kind = "authentication_error"
		case 403:
			kind = "permission_error"
		case 404:
			kind = "not_found_error"
		case 409:
			kind = "conflict_error"
		case 429:
			kind = "rate_limit_error"
		case 504:
			kind = "timeout_error"
		}
		detail["type"] = kind
	}
	lower := strings.ToLower(message)
	for _, part := range []string{"maximum context length", "exceeds the model's context window", "context length exceeded"} {
		if strings.Contains(lower, part) {
			if _, ok := detail["code"]; !ok {
				detail["code"] = "context_length_exceeded"
			}
			if code >= 500 {
				code = 400
				detail["type"] = "invalid_request_error"
			}
			break
		}
	}
	return code, map[string]any{"error": detail}
}
