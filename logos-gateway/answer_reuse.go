package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"logos.local/gateway/answerreuse"
)

func (g *Gateway) serveCached(w http.ResponseWriter, r *http.Request, k *gatewayKey, d deployment, fields object, op string, start time.Time) bool {
	scope, err := answerreuse.Scope(r.Header, k.team, k.id)
	if err != nil {
		reject(w, err.Error(), 400)
		return true
	}
	if scope == "" {
		return false
	}
	question := answerreuse.Question(fields, op, bodyStream(fields))
	if question == "" {
		return false
	}
	a, err := answerreuse.Lookup(r.Context(), g.db, g.encoder.encode, scope, question)
	if err != nil {
		log.Printf("answer cache lookup failed: %T", err)
		k.cacheMiss = &answerreuse.Match{}
		return false
	}
	if !a.Accepted() {
		k.cacheMiss = &a.Match
		return false
	}
	out, err := a.Payload()
	if err != nil {
		return false
	}
	res, err := g.db.ExecContext(r.Context(), `WITH hit AS (
	UPDATE answer_cache SET hit_count=hit_count+1,last_hit_at=now() WHERE id=$1 AND context_id=$2 RETURNING id)
	INSERT INTO log_entry(timestamp_request,timestamp_response,request_id,api_key_id,team_id,user_id,environment,
	model_id,result_status,cost_finalized,settled_cost_micro_cents,privacy_level,cache_hit,cache_entry_id,cache_similarity,cache_nearest_entry_id,cache_top_k_agreed,requested_model)
	SELECT $3,now(),'gw-'||gen_random_uuid(),$4,nullif($5,0),nullif($6,0),$7,$8,'success',true,0,$9::logging_enum,true,id,$10,id,true,$11::text FROM hit`, a.Entry, scope, start, k.id, k.team, k.user, k.environment, d.model, k.level, a.Score, d.requestedModel())
	if err != nil {
		log.Printf("record cache hit: %T", err)
		return false
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false
	}
	a.Headers(w.Header())
	_ = json.NewEncoder(w).Encode(out)
	return true
}
func (g *Gateway) recordCacheMiss(ctx context.Context, id int, m *answerreuse.Match) {
	if id == 0 || m == nil {
		return
	}
	_, err := g.db.ExecContext(ctx, `UPDATE log_entry SET cache_hit=false,cache_nearest_entry_id=nullif($2,0),
	cache_similarity=CASE WHEN $2=0 THEN NULL ELSE $3::real END,cache_top_k_agreed=CASE WHEN $2=0 THEN NULL ELSE $4::boolean END WHERE id=$1`, id, m.Entry, m.Score, m.Agreed)
	if err != nil {
		log.Printf("record cache miss: %T", err)
	}
}
