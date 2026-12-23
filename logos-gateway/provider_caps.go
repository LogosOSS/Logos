package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lib/pq"
)

type providerLease struct {
	expires   time.Time
	providers map[int]bool
}

type providerCaps struct {
	active  atomic.Pointer[providerLease]
	blocked atomic.Pointer[providerLease]
}

// Only immutable sets are published. A failed spend query still leaves a short
// lease on the set of providers known to have a limit. Those providers fail
// closed once the last successful spend snapshot expires.
func (a *admission) checkProviderCap(_ context.Context, provider int) *admissionFailure {
	now := time.Now()
	if l := a.caps.blocked.Load(); l != nil && now.Before(l.expires) {
		if l.providers[provider] {
			return &admissionFailure{402, "Provider monthly spend limit reached", nil}
		}
		return nil
	}
	if l := a.caps.active.Load(); l != nil && now.Before(l.expires) && !l.providers[provider] {
		return nil
	}
	return &admissionFailure{503, "Provider monthly spend limit is unavailable", nil}
}

func (a *admission) refreshProviderCaps(ctx context.Context) error {
	expires := time.Now().Add(5 * time.Second)
	// Always get one row for the database's UTC month, even with no caps.
	rows, err := a.db.QueryContext(ctx, `WITH month AS (
 SELECT date_trunc('month',statement_timestamp() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS start
 ), policy AS (
 SELECT DISTINCT ON(p.provider_id) p.provider_id,p.limit_micro_cents
 FROM provider_spend_policies p CROSS JOIN month
 WHERE p.effective_month<=(month.start AT TIME ZONE 'UTC')::date
 ORDER BY p.provider_id,p.effective_month DESC
 )
 SELECT month.start,coalesce(policy.provider_id,0),coalesce(policy.limit_micro_cents,0)
 FROM month LEFT JOIN policy ON policy.limit_micro_cents IS NOT NULL`)
	if err != nil {
		return err
	}
	var month time.Time
	active := map[int]bool{}
	ids := []int64{}
	limits := []int64{}
	for rows.Next() {
		var provider int
		var limit int64
		if err := rows.Scan(&month, &provider, &limit); err != nil {
			rows.Close()
			return err
		}
		if provider != 0 {
			active[provider] = true
			ids = append(ids, int64(provider))
			limits = append(limits, limit)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	a.caps.active.Store(&providerLease{expires, active})
	blocked := map[int]bool{}
	if len(ids) > 0 {
		// Finalized charges use the provider cost index. The two gateway-only
		// populations are normally small and keep reservations and delayed
		// finalization from disappearing from the provider total.
		rows, err = a.db.QueryContext(ctx, `SELECT provider FROM unnest($1::integer[],$2::bigint[]) AS p(provider,cap)
   WHERE cap=0 OR cap<=(
    SELECT coalesce(sum(settled_cost_micro_cents),0) FROM log_entry
     WHERE provider_id=p.provider AND timestamp_request>=$3 AND timestamp_request<$4
      AND cost_finalized AND settled_cost_micro_cents>0 AND result_status IN ('success','error','timeout')
   )+(
    SELECT coalesce(sum(lec.cost_micro_cents),0) FROM log_entry le JOIN log_entry_cost lec ON lec.log_entry_id=le.id
     WHERE le.provider_id=p.provider AND le.timestamp_request>=$3 AND le.timestamp_request<$4
      AND le.cost_finalized IS NOT TRUE AND le.result_status IN ('success','error','timeout')
   )+(
    SELECT coalesce(sum(settled_cost_micro_cents),0) FROM log_entry
     WHERE provider_id=p.provider AND timestamp_request>=$3 AND timestamp_request<$4
      AND result_status IS NULL AND request_id LIKE 'gw-%' AND settled_cost_micro_cents>0
   )`,
			pq.Array(ids), pq.Array(limits), month.UTC(), month.UTC().AddDate(0, 1, 0))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				return err
			}
			blocked[id] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	a.caps.blocked.Store(&providerLease{expires, blocked})
	return nil
}

func internalBearer(r *http.Request) bool {
	secret := os.Getenv("LOGOS_INTERNAL_SECRET")
	expected := sha256.Sum256([]byte("Bearer " + secret))
	actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	return len(r.Header.Values("Authorization")) == 1 && strings.TrimSpace(secret) != "" && subtle.ConstantTimeCompare(expected[:], actual[:]) == 1
}

func (g *Gateway) providerSpendStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		reject(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !internalBearer(r) {
		reject(w, "Invalid internal authorization", http.StatusUnauthorized)
		return
	}
	if values, ok := r.URL.Query()["provider_id"]; ok {
		id, err := strconv.ParseInt(values[0], 10, 32)
		if len(values) != 1 || err != nil || id <= 0 {
			reject(w, "Invalid provider ID", http.StatusBadRequest)
			return
		}
		if denied := g.admission.checkProviderCap(r.Context(), int(id)); denied != nil {
			reject(w, denied.message, denied.status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	lease := g.admission.caps.blocked.Load()
	if lease == nil || time.Until(lease.expires) < time.Millisecond {
		reject(w, "Provider monthly spend limit is unavailable", http.StatusServiceUnavailable)
		return
	}
	ids := make([]int, 0, len(lease.providers))
	for id := range lease.providers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	ttl := time.Until(lease.expires).Milliseconds()
	if ttl <= 0 {
		reject(w, "Provider monthly spend limit is unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(struct {
		Ids []int `json:"blocked_provider_ids"`
		TTL int64 `json:"valid_for_ms"`
	}{ids, ttl})
}
