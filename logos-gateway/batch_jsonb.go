package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lib/pq"
)

const queueStorageError = `{"error":{"message":"The provider response cannot be stored as a batch result"}}`

// PostgreSQL text cannot represent NUL. Decode only affected payloads so
// literal backslashes and numbers outside the exact float64 range survive.
func queuePayload(body []byte) (any, bool) {
	if len(body) == 0 {
		return nil, true
	}
	if !json.Valid(body) {
		return strings.ReplaceAll(string(body), "\x00", ""), true
	}
	// json.Valid accepts malformed UTF-8 in quoted strings. Passing the
	// original bytes as RawMessage would fail even before the JSONB cast.
	if !utf8.Valid(body) {
		return nil, false
	}
	if !bytes.Contains(body, []byte(`\u0000`)) {
		return json.RawMessage(body), true
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err != nil {
		return nil, false
	}
	return cleanQueueStrings(payload)
}

func cleanQueueStrings(value any) (any, bool) {
	switch v := value.(type) {
	case string:
		return strings.ReplaceAll(v, "\x00", ""), true
	case []any:
		for i, child := range v {
			clean, ok := cleanQueueStrings(child)
			if !ok {
				return nil, false
			}
			v[i] = clean
		}
	case map[string]any:
		for key, child := range v {
			// Renaming a field could overwrite a distinct key.
			if strings.ContainsRune(key, 0) {
				return nil, false
			}
			clean, ok := cleanQueueStrings(child)
			if !ok {
				return nil, false
			}
			v[key] = clean
		}
	}
	return value, true
}

func queueResult(custom string, status int, body []byte) ([]byte, bool) {
	payload, ok := queuePayload(body)
	if !ok {
		status = http.StatusBadGateway
		body = []byte(queueStorageError)
		payload = json.RawMessage(body)
	}
	failed := status >= 400
	row := map[string]any{
		"id": queueID("resp"), "custom_id": custom, "error": nil,
		"response": map[string]any{"status_code": status, "request_id": nil, "body": payload},
	}
	if failed {
		var envelope struct{ Error struct{ Message string } }
		_ = json.Unmarshal(body, &envelope)
		message := strings.ReplaceAll(envelope.Error.Message, "\x00", "")
		if message == "" {
			message = fmt.Sprintf("request failed with %d", status)
		}
		row["error"] = map[string]string{"code": strconv.Itoa(status), "message": message}
	}
	out, _ := json.Marshal(row)
	return out, failed
}

// JSONB also rejects valid JSON such as out-of-range numbers. Verify the
// offending value after the failed transaction has rolled back. Independent
// database failures must remain visible and leave the batch resumable.
func (g *Gateway) rejectedQueueJSON(ctx context.Context, row []byte, err error) bool {
	var pg *pq.Error
	if err == nil || !errors.As(err, &pg) || pg.Code.Class() != "22" {
		return false
	}
	var valid bool
	return g.db.QueryRowContext(ctx, "SELECT pg_input_is_valid($1::text, 'jsonb')", string(row)).Scan(&valid) == nil && !valid
}
