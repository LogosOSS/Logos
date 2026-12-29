package inference

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"logos.local/gateway/answerreuse"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

// A hit needs a current grant but does not reserve a lane or consume model quota.
func (a *API) cachedAnswer(w http.ResponseWriter, r *http.Request, c identity.Caller, op string, raw []byte, requested string, at time.Time, timeout time.Duration) (*answerreuse.Match, bool) {
	team := 0
	if c.Team != nil {
		team = *c.Team
	}
	scope, err := answerreuse.Scope(r.Header, team, c.ID)
	if err != nil {
		identity.PublicError(w, 400, err.Error())
		return nil, true
	}
	if scope == "" || op != "v1/chat/completions" || r.Header.Get("X-Logos-Provider") != "" {
		return nil, false
	}
	if _, maintenance := r.Context().Value(benchmarkKey{}).(BenchmarkTarget); maintenance {
		return nil, false
	}
	pin, problem := handoff(r.Header)
	if problem != nil || pin != nil && !strings.Contains(r.Header.Get("X-Logos-Gateway-Local-Deployment"), "/~") {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, false
	}
	stream := string(fields["stream"])
	question := answerreuse.Question(fields, "chat/completions", stream != "" && stream != "false" && stream != "null")
	if question == "" {
		return nil, false
	}
	ctx := r.Context()
	if (requested != "" && !protocols.VirtualModel(requested)) || pin != nil {
		eligible, problem := a.choices(ctx, c, r.Header, requested, nil, "")
		if problem != nil || len(eligible) == 0 || eligible[0].kind != "logosnode" {
			return nil, false
		}
	} else {
		p, problem := resolvePolicy(ctx, a.DB, r.Header, c)
		if problem != nil || protocols.VirtualModel(requested) && p.applyVirtual(requested, len(r.Header.Values("Policy")) != 0) != nil {
			return nil, false
		}
		permitted, problem := allowedDeployments(ctx, a.Candidates, c.ID)
		if problem != nil || !slices.ContainsFunc(permitted, p.allows) {
			return nil, false
		}
	}
	ans, err := answerreuse.Lookup(ctx, a.DB, a.EncodeAnswer, scope, question)
	if err != nil {
		return &answerreuse.Match{}, false
	}
	if !ans.Accepted() {
		return &ans.Match, false
	}
	payload, err := ans.Payload()
	if err != nil {
		return nil, false
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, false
	}
	defer tx.Rollback()
	ip := ""
	if a.ClientIP != nil {
		ip = a.ClientIP(r)
	}
	// The insert and hit counter must use the same transaction.
	rec, err := beginRecord(ctx, tx, nil, a.RequestOwner, routingObservation{}, c, r, raw, ip, at, timeout)
	if err != nil {
		return nil, false
	}
	result, err := tx.ExecContext(ctx, `WITH hit AS (UPDATE answer_cache SET hit_count=hit_count+1,last_hit_at=now() WHERE id=$1 AND context_id=$2 AND answer_template=$3 RETURNING id)
 UPDATE log_entry SET cache_hit=true,cache_top_k_agreed=true,cache_entry_id=hit.id,cache_nearest_entry_id=hit.id,cache_similarity=$4,result_status='success',timestamp_response=clock_timestamp(),settled_cost_micro_cents=0,cost_finalized=true,response_payload=CASE WHEN privacy_level='FULL' THEN $5::jsonb END FROM hit WHERE log_entry.id=$6`, ans.Entry, scope, ans.Text, ans.Score, string(b), rec.id)
	if err != nil {
		return nil, false
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 || tx.Commit() != nil {
		return nil, false
	}
	ans.Headers(w.Header())
	w.Header().Set("X-Request-ID", rec.request)
	_, _ = w.Write(b)
	return nil, true
}
