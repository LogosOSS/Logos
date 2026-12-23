package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Python and Go deployments share durable receipts. The digest includes the
// operation, issue time and arguments in Python's sorted, ASCII JSON encoding.
func receiptString(out *strings.Builder, value string) {
	out.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			switch {
			case r >= 32 && r < 127:
				out.WriteRune(r)
			case r <= 0xffff:
				fmt.Fprintf(out, `\u%04x`, r)
			default:
				hi, lo := utf16.EncodeRune(r)
				fmt.Fprintf(out, `\u%04x\u%04x`, hi, lo)
			}
		}
	}
	out.WriteByte('"')
}

func receiptJSON(out *strings.Builder, value any) error {
	switch v := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case int64:
		out.WriteString(strconv.FormatInt(v, 10))
	case string:
		receiptString(out, v)
	case json.Number:
		raw := string(v)
		if !strings.ContainsAny(raw, ".eE") {
			if raw == "-0" {
				raw = "0"
			}
			out.WriteString(raw)
			return nil
		}
		f, err := v.Float64()
		if err != nil {
			return err
		}
		format := byte('f')
		if a := math.Abs(f); a != 0 && (a < 1e-4 || a >= 1e16) {
			format = 'e'
		}
		value := strconv.FormatFloat(f, format, -1, 64)
		if format == 'f' && !strings.Contains(value, ".") {
			value += ".0"
		}
		out.WriteString(value)
	case []any:
		out.WriteByte('[')
		for i, entry := range v {
			if i != 0 {
				out.WriteByte(',')
			}
			if err := receiptJSON(out, entry); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case map[string]any:
		out.WriteByte('{')
		for i, k := range slices.Sorted(maps.Keys(v)) {
			if i != 0 {
				out.WriteByte(',')
			}
			receiptString(out, k)
			out.WriteByte(':')
			if err := receiptJSON(out, v[k]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return errors.New("invalid JSON value")
	}
	return nil
}

type workerWrite struct {
	id, operation, digest string
	issued                int64
	arguments             map[string]any
}

var errWriteMetadata = errors.New("A write requires its request ID and UTC issue time")
var errArguments = errors.New("Invalid worker operation arguments")
var errReceiptConflict = errors.New("Request ID already belongs to a different operation")
var errWriteExpired = errors.New("Worker write expired")
var errWriteFuture = errors.New("Worker request is in the future")
var errNotAssigned = errors.New("Session is not assigned to this worker")

func intArg(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		f, err := n.Float64()
		return int64(f), err == nil && f >= math.MinInt64 && f < math.MaxInt64 && f == math.Trunc(f)
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i, err == nil
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	default:
		return 0, false
	}
}
func decodeWrite(body io.Reader, op string) (workerWrite, error) {
	var args map[string]any
	decoder := json.NewDecoder(body)
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil || args == nil || decoder.Decode(new(any)) != io.EOF {
		return workerWrite{}, errArguments
	}
	key, _ := args["_request_id"].(string)
	key, validKey := canonicalUUID(key)
	issued, ok := intArg(args["_issued_at"])
	if !ok || !validKey {
		return workerWrite{}, errWriteMetadata
	}
	delete(args, "_issued_at")
	delete(args, "_request_id")
	var encoded strings.Builder
	if err := receiptJSON(&encoded, []any{op, issued, args}); err != nil {
		return workerWrite{}, errArguments
	}
	return workerWrite{key, op, fmt.Sprintf("%x", sha256.Sum256([]byte(encoded.String()))), issued, args}, nil
}

var receiptOperations = map[string]bool{"submit_analysis": true, "retry_session": true, "mark_analysis_failed": true, "record_session_activity": true, "add_event": true, "update_session_usage": true, "record_reply_attempt": true, "abandon_reply": true,
	"set_agent_inference_grant": true, "clear_agent_inference_client_tag": true, "archive_workspace": true, "rename_workspace": true, "set_workspace_base_branch": true, "claim_session": true, "update_session": true, "transition_session": true, "record_memory_peaks": true}
var eventKinds = map[string]bool{"log": true, "status": true, "pull_request": true, "deploy": true, "screenshot": true, "capacity": true, "error": true}

func runMutation(ctx context.Context, tx *sql.Tx, worker string, call workerWrite) (int64, error) {
	args := call.arguments
	id, ok := intArg(args["session_id"])
	if !ok {
		return 0, errArguments
	}
	var owns bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent_sessions WHERE id=$1 AND worker_id=$2)", id, worker).Scan(&owns); err != nil {
		return 0, err
	}
	if !owns {
		return 0, errNotAssigned
	}
	var err error
	switch call.operation {
	case "add_event":
		kind, _ := args["kind"].(string)
		payload, ok := args["payload"].(map[string]any)
		if len(args) != 3 || !eventKinds[kind] || !ok {
			return 0, errArguments
		}
		if completionEvent(kind, payload) {
			var locked int64
			err = tx.QueryRowContext(ctx, "SELECT id FROM agent_sessions WHERE id=$1 AND worker_id=$2 FOR UPDATE", id, worker).Scan(&locked)
			if errors.Is(err, sql.ErrNoRows) {
				return 0, errNotAssigned
			}
			if err != nil {
				return 0, err
			}
			return id, insertCompletionEvent(ctx, tx, id, kind, payload)
		}
		data, e := json.Marshal(payload)
		if e != nil {
			return 0, errArguments
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO agent_events(session_id,kind,payload) VALUES ($1,$2,$3::jsonb)", id, kind, string(data))
		return id, err
	case "mark_analysis_failed":
		reason, ok := args["error"].(string)
		if !ok || len(args) != 2 {
			return 0, errArguments
		}
		if cancelled, err := analysisCancelled(ctx, tx, id, worker); err != nil || cancelled {
			return 0, err
		}
		err = failAnalysis(ctx, tx, id, reason)
	case "record_session_activity":
		err = recordActivity(ctx, tx, worker, id, args)
	case "record_reply_attempt":
		delivered, ok := boolArg(args["delivered"])
		if len(args) != 2 || !ok {
			return 0, errArguments
		}
		_, err = tx.ExecContext(ctx, "UPDATE agent_sessions SET reply_attempts=reply_attempts+1,reply_posted_at=CASE WHEN $1 THEN now() ELSE reply_posted_at END WHERE id=$2", delivered, id)
	case "abandon_reply":
		attempts, ok := intArg(args["attempts"])
		if len(args) != 2 || !ok {
			return 0, errArguments
		}
		_, err = tx.ExecContext(ctx, "UPDATE agent_sessions SET reply_attempts=greatest(reply_attempts,$1) WHERE id=$2", attempts, id)
	case "update_session_usage":
		in, iok := intArg(args["tokens_in"])
		out, ook := intArg(args["tokens_out"])
		if len(args) != 3 || !iok || !ook {
			return 0, errArguments
		}
		_, err = tx.ExecContext(ctx, "UPDATE agent_sessions SET tokens_in=greatest(coalesce(tokens_in,0),$1::int),tokens_out=greatest(coalesce(tokens_out,0),$2::int) WHERE id=$3", in, out, id)
	default:
		return 0, errArguments
	}
	return 0, err
}
func boolArg(value any) (bool, bool) {
	if b, ok := value.(bool); ok {
		return b, true
	}
	switch strings.ToLower(fmt.Sprint(value)) {
	case "1", "on", "true", "t", "yes", "y":
		return true, true
	case "0", "off", "false", "f", "no", "n":
		return false, true
	default:
		return false, false
	}
}

// A lost HTTP response must return the old result even after the request
// expires. The receipt and mutation commit together under the same advisory
// lock as the Python worker API.
func (d database) write(ctx context.Context, worker string, call workerWrite) (json.RawMessage, int64, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "agent-worker/"+worker+"/"+call.id); err != nil {
		return nil, 0, err
	}
	var digest string
	var result json.RawMessage
	err = tx.QueryRowContext(ctx, "SELECT request_digest,result FROM agent_worker_receipts WHERE worker_id=$1 AND request_id=$2", worker, call.id).Scan(&digest, &result)
	if err == nil {
		if digest != call.digest {
			return nil, 0, errReceiptConflict
		}
		return result, 0, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, err
	}
	now := time.Now().Unix()
	if call.issued <= now-86400 {
		return nil, 0, errWriteExpired
	}
	if call.issued > now+300 {
		return nil, 0, errWriteFuture
	}
	result, ring, err := executeWrite(ctx, tx, worker, call)
	if err != nil {
		return nil, 0, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO agent_worker_receipts(worker_id,request_id,request_digest,result) VALUES($1,$2,$3,$4::jsonb)", worker, call.id, call.digest, string(result)); err != nil {
		return nil, 0, err
	}
	if strings.HasSuffix(call.id, "00") {
		if _, err = tx.ExecContext(ctx, "DELETE FROM agent_worker_receipts WHERE created_at<now()-interval '2 days'"); err != nil {
			return nil, 0, err
		}
	}
	return result, ring, tx.Commit()
}

func (a *agentAPI) workerWrite(w http.ResponseWriter, r *http.Request, worker, op string) {
	call, err := decodeWrite(r.Body, op)
	if err != nil {
		reject(w, 422, err.Error())
		return
	}
	value, ring, err := a.store.write(r.Context(), worker, call)
	if err != nil {
		switch err {
		case errWriteExpired:
			w.Header().Set("X-Logos-Worker-Error", "expired-write")
			reject(w, 409, err.Error())
		case errWriteFuture, errReceiptConflict:
			reject(w, 409, err.Error())
		case errStaleWorker:
			reject(w, 503, err.Error())
		case errNotAssigned, errWorkspaceOwner:
			reject(w, 404, err.Error())
		case errArguments, errPatchFields, errTransitionFields:
			reject(w, 422, err.Error())
		default:
			http.Error(w, "Internal Server Error", 500)
		}
		return
	}
	if ring != 0 {
		a.watchers.notify(ring)
	}
	respond(w, 200, value)
}
