// Package answerreuse implements the common gateway and orchestrator answer-cache contract.
package answerreuse

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

type Match struct {
	Entry  int
	Score  float64
	Agreed bool
}
type Answer struct {
	Match
	Text, Intent, Source string
	SourceModel          sql.NullInt64
}

func Scope(h http.Header, team, key int) (string, error) {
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
	if team != 0 {
		return fmt.Sprintf("team:%d:%s", team, id), nil
	}
	return fmt.Sprintf("key:%d:%s", key, id), nil
}
func Question(fields map[string]json.RawMessage, op string, stream bool) string {
	if op != "chat/completions" || stream {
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
	var messages []map[string]json.RawMessage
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
	return NormalizeQuestion(q)
}

// NormalizeQuestion returns the shared storage and lookup key for a question.
func NormalizeQuestion(q string) string {
	return strings.Join(strings.Fields(placeholders.ReplaceAllString(q, " ")), " ")
}

const cacheNearestSQL = `SELECT e.id,e.answer_template,e.intent,e.source,e.source_model_id,
 (SELECT sum(x::double precision*y::double precision) FROM unnest($2::real[],e.embedding) AS v(x,y)) similarity
 FROM answer_cache e WHERE e.context_id=$1 ORDER BY similarity DESC,e.id LIMIT 3`

func Lookup(ctx context.Context, db *sql.DB, encode func(context.Context, string) ([]float32, error), scope, question string) (Answer, error) {
	// Reuse a seeded embedding for identical normalized text. New wording
	// must be encoded in the same vector space as the administrator's seeds.
	var stored pq.Float32Array
	var nfd string
	var populated bool
	err := db.QueryRowContext(ctx, `SELECT
		(SELECT embedding FROM answer_cache WHERE context_id=$1 AND question_normalized=$2),
		normalize('query: '||$2,NFD), EXISTS(SELECT FROM answer_cache WHERE context_id=$1)`, scope, question).Scan(&stored, &nfd, &populated)
	if err != nil || !populated {
		return Answer{}, err
	}
	if len(stored) == 0 {
		if encode == nil {
			return Answer{}, fmt.Errorf("answer encoder unavailable")
		}
		stored, err = encode(ctx, nfd)
		if err != nil {
			return Answer{}, err
		}
	}
	rows, err := db.QueryContext(ctx, cacheNearestSQL, scope, stored)
	if err != nil {
		return Answer{}, err
	}
	defer rows.Close()
	answers := make([]Answer, 0, 3)
	for rows.Next() {
		var a Answer
		if err := rows.Scan(&a.Entry, &a.Text, &a.Intent, &a.Source, &a.SourceModel, &a.Score); err != nil {
			return Answer{}, err
		}
		answers = append(answers, a)
	}
	if err := rows.Err(); err != nil {
		return Answer{}, err
	}
	if len(answers) == 0 {
		return Answer{}, nil
	}
	a := answers[0]
	a.Agreed = len(answers) == 3 && a.Intent == answers[1].Intent && a.Intent == answers[2].Intent
	return a, nil
}
func (a Answer) Accepted() bool { return a.Agreed && a.Score >= .85 }
func (a Answer) Payload() (map[string]any, error) {
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	cacheID := fmt.Sprintf("chatcmpl-cache-%d-%s", a.Entry, hex.EncodeToString(id[:]))
	meta := map[string]any{"cache_hit": true, "entry_id": a.Entry, "similarity": math.Round(a.Score*1e4) / 1e4, "intent": a.Intent, "source": a.Source, "source_model_id": nil}
	if a.SourceModel.Valid {
		meta["source_model_id"] = a.SourceModel.Int64
	}
	out := map[string]any{"id": cacheID, "object": "chat.completion", "created": time.Now().Unix(), "model": "logos-answer-cache",
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": a.Text}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}, "logos": map[string]any{"answer_reuse": meta}}
	return out, nil
}
func (a Answer) Headers(h http.Header) {
	h.Set("Content-Type", "application/json")
	h.Set("X-Logos-Cache", "hit")
	h.Set("X-Logos-Cache-Entry", strconv.Itoa(a.Entry))
	h.Set("X-Logos-Cache-Similarity", fmt.Sprintf("%.4f", a.Score))
	if a.SourceModel.Valid {
		h.Set("X-Logos-Cache-Source-Model", strconv.FormatInt(a.SourceModel.Int64, 10))
	}
}
