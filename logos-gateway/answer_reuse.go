package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lib/pq"
)

var placeholders = regexp.MustCompile(`\{\{.*?\}\}`)

type cacheMatch struct {
	entry  int
	score  float64
	agreed bool
}
type cacheAnswer struct {
	cacheMatch
	answer, intent, source string
	sourceModel            sql.NullInt64
}

func cacheScope(h http.Header, k gatewayKey) (string, error) {
	raw := h.Values("Logos-Context")
	if len(raw) == 0 {
		raw = h.Values("Logos_context")
	}
	if len(raw) == 0 {
		return "", nil
	}
	id := strings.TrimSpace(raw[0])
	if id == "" {
		return "", nil
	}
	if utf8.RuneCountInString(id) > 200 {
		return "", fmt.Errorf("logos-context must be at most 200 characters")
	}
	for _, r := range id {
		if r < 32 || r == 127 {
			return "", fmt.Errorf("logos-context must not contain control characters")
		}
	}
	if k.team != 0 {
		return fmt.Sprintf("team:%d:%s", k.team, id), nil
	}
	return fmt.Sprintf("key:%d:%s", k.id, id), nil
}
func reusableQuestion(fields object, op string) string {
	if op != "chat/completions" || bodyStream(fields) {
		return ""
	}
	for k, v := range fields {
		if string(v) == "null" {
			continue
		}
		switch k {
		case "model", "messages", "temperature", "top_p", "seed", "n", "stream", "user", "metadata", "store", "timeout_s":
		default:
			return ""
		}
	}
	if n := fields["n"]; len(n) > 0 && string(n) != "null" {
		var count float64
		if json.Unmarshal(n, &count) != nil || count != 1 {
			return ""
		}
	}
	var messages []object
	if json.Unmarshal(fields["messages"], &messages) != nil || len(messages) != 1 {
		return ""
	}
	m := messages[0]
	if string(m["role"]) != `"user"` {
		return ""
	}
	for k, v := range m {
		if k != "content" && k != "role" && string(v) != "null" {
			return ""
		}
	}
	var q string
	if json.Unmarshal(m["content"], &q) != nil {
		return ""
	}
	return strings.Join(strings.Fields(placeholders.ReplaceAllString(q, " ")), " ")
}

const cacheNearestSQL = `SELECT e.id,e.answer_template,e.intent,e.source,e.source_model_id,
 (SELECT sum(x::double precision*y::double precision) FROM unnest($2::real[],e.embedding) AS v(x,y)) similarity
 FROM answer_cache e WHERE e.context_id=$1 ORDER BY similarity DESC,e.id LIMIT 3`

func (g *Gateway) lookupCached(ctx context.Context, scope, question string) (cacheAnswer, error) {
	// Reuse a seeded embedding for identical normalized text. New wording
	// must be encoded in the same vector space as the administrator's seeds.
	var stored pq.Float32Array
	var nfd string
	var populated bool
	err := g.db.QueryRowContext(ctx, `SELECT
		(SELECT embedding FROM answer_cache WHERE context_id=$1 AND question_normalized=$2),
		normalize('query: '||$2,NFD), EXISTS(SELECT FROM answer_cache WHERE context_id=$1)`, scope, question).Scan(&stored, &nfd, &populated)
	if err != nil || !populated {
		return cacheAnswer{}, err
	}
	if len(stored) == 0 {
		stored, err = g.encoder.encode(ctx, nfd)
		if err != nil {
			return cacheAnswer{}, err
		}
	}
	rows, err := g.db.QueryContext(ctx, cacheNearestSQL, scope, stored)
	if err != nil {
		return cacheAnswer{}, err
	}
	defer rows.Close()
	answers := make([]cacheAnswer, 0, 3)
	for rows.Next() {
		var a cacheAnswer
		if err := rows.Scan(&a.entry, &a.answer, &a.intent, &a.source, &a.sourceModel, &a.score); err != nil {
			return cacheAnswer{}, err
		}
		answers = append(answers, a)
	}
	if err := rows.Err(); err != nil {
		return cacheAnswer{}, err
	}
	if len(answers) == 0 {
		return cacheAnswer{}, nil
	}
	a := answers[0]
	a.agreed = len(answers) == 3 && a.intent == answers[1].intent && a.intent == answers[2].intent
	return a, nil
}
func (g *Gateway) serveCached(w http.ResponseWriter, r *http.Request, k *gatewayKey, d deployment, fields object, op string, start time.Time) bool {
	scope, err := cacheScope(r.Header, *k)
	if err != nil {
		reject(w, err.Error(), 400)
		return true
	}
	if scope == "" {
		return false
	}
	question := reusableQuestion(fields, op)
	if question == "" {
		return false
	}
	a, err := g.lookupCached(r.Context(), scope, question)
	if err != nil {
		log.Printf("answer cache lookup failed: %T", err)
		k.cacheMiss = &cacheMatch{}
		return false
	}
	if a.score < 0.85 || !a.agreed {
		k.cacheMiss = &a.cacheMatch
		return false
	}
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return false
	}
	cacheID := fmt.Sprintf("chatcmpl-cache-%d-%s", a.entry, hex.EncodeToString(id[:]))
	meta := map[string]any{"cache_hit": true, "entry_id": a.entry, "similarity": math.Round(a.score*1e4) / 1e4, "intent": a.intent, "source": a.source, "source_model_id": nil}
	if a.sourceModel.Valid {
		meta["source_model_id"] = a.sourceModel.Int64
	}
	out := map[string]any{"id": cacheID, "object": "chat.completion", "created": time.Now().Unix(), "model": "logos-answer-cache",
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": a.answer}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}, "logos": map[string]any{"answer_reuse": meta}}
	res, err := g.db.ExecContext(r.Context(), `WITH hit AS (
	UPDATE answer_cache SET hit_count=hit_count+1,last_hit_at=now() WHERE id=$1 AND context_id=$2 RETURNING id)
	INSERT INTO log_entry(timestamp_request,timestamp_response,request_id,api_key_id,team_id,user_id,environment,
	model_id,result_status,cost_finalized,settled_cost_micro_cents,privacy_level,cache_hit,cache_entry_id,cache_similarity,cache_nearest_entry_id,cache_top_k_agreed,requested_model)
	SELECT $3,now(),'gw-'||gen_random_uuid(),$4,nullif($5,0),nullif($6,0),$7,$8,'success',true,0,$9::logging_enum,true,id,$10,id,true,$11::text FROM hit`, a.entry, scope, start, k.id, k.team, k.user, k.environment, d.model, k.level, a.score, d.requestedModel())
	if err != nil {
		log.Printf("record cache hit: %T", err)
		return false
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Logos-Cache", "hit")
	w.Header().Set("X-Logos-Cache-Entry", strconv.Itoa(a.entry))
	w.Header().Set("X-Logos-Cache-Similarity", fmt.Sprintf("%.4f", a.score))
	if a.sourceModel.Valid {
		w.Header().Set("X-Logos-Cache-Source-Model", strconv.FormatInt(a.sourceModel.Int64, 10))
	}
	_ = json.NewEncoder(w).Encode(out)
	return true
}
func (g *Gateway) recordCacheMiss(ctx context.Context, id int, m *cacheMatch) {
	if id == 0 || m == nil {
		return
	}
	_, err := g.db.ExecContext(ctx, `UPDATE log_entry SET cache_hit=false,cache_nearest_entry_id=nullif($2,0),
	cache_similarity=CASE WHEN $2=0 THEN NULL ELSE $3::real END,cache_top_k_agreed=CASE WHEN $2=0 THEN NULL ELSE $4::boolean END WHERE id=$1`, id, m.entry, m.score, m.agreed)
	if err != nil {
		log.Printf("record cache miss: %T", err)
	}
}
