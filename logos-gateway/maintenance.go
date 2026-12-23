package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"
)

type accountingConfig struct {
	cacheTTL, cacheStale                time.Duration
	reservation                         int64
	staleMinutes                        int64
	reconcileInterval, finalizeInterval time.Duration
	finalizeBatch, finalizeMax          int64
}

const defaultEstimateMicroCents = 1_000_000

func (c accountingConfig) estimate() int64 {
	if c.reservation > 0 {
		return c.reservation
	}
	return defaultEstimateMicroCents
}

func accountingSetting(key string, defaultValue, minValue int64) int64 {
	v := os.Getenv("LOGOS_GATEWAY_" + key)
	if v == "" {
		return defaultValue
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		panic(fmt.Sprintf("invalid LOGOS_GATEWAY_%s", key))
	}
	return max(n, minValue)
}
func accountingSeconds(key string, defaultValue, minValue int64) time.Duration {
	n := accountingSetting(key, defaultValue, minValue)
	if n > int64((1<<63-1)/time.Second) {
		panic(fmt.Sprintf("invalid LOGOS_GATEWAY_%s", key))
	}
	return time.Duration(n) * time.Second
}
func loadAccountingConfig() accountingConfig {
	ttl := accountingSeconds("BUDGET_CACHE_TTL_SECONDS", 15, 0)
	return accountingConfig{
		cacheTTL: ttl, cacheStale: max(ttl, accountingSeconds("BUDGET_CACHE_MAX_STALE_SECONDS", 60, 0)),
		reservation:       accountingSetting("BUDGET_RESERVATION_MICRO_CENTS", defaultEstimateMicroCents, 0),
		staleMinutes:      accountingSetting("BUDGET_RESERVATION_STALE_MINUTES", 30, 1),
		reconcileInterval: accountingSeconds("BUDGET_RESERVATION_RECONCILE_SECONDS", 60, 1),
		finalizeInterval:  accountingSeconds("COST_FINALIZE_SECONDS", 60, 1),
		finalizeBatch:     accountingSetting("COST_FINALIZE_BATCH_SIZE", 1000, 1), finalizeMax: accountingSetting("COST_FINALIZE_MAX_BATCHES", 50, 1),
	}
}

func (a *admission) start(ctx context.Context) {
	// Prime the cap lease before serving cloud traffic. The next regular refresh
	// can recover from a failed first read without restarting the listener.
	refresh := func(ctx context.Context) error {
		q, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return a.refreshProviderCaps(q)
	}
	if err := refresh(ctx); err != nil {
		log.Printf("provider spend snapshot: %v", err)
	}
	go scheduled(ctx, "provider spend snapshot", 3*time.Second, refresh)
	go scheduled(ctx, "expired budget entries", time.Minute, func(context.Context) error { a.snapshots.prune(); return nil })
	go scheduled(ctx, "abandoned reservations", a.config.reconcileInterval, a.reconcileStale)
	go scheduled(ctx, "unfinalized charges", a.config.finalizeInterval, a.finalizeUnsettled)
	go func() {
		<-ctx.Done()
		for {
			select {
			case conn := <-a.redis.idle:
				conn.Close()
			default:
				return
			}
		}
	}()
}
func scheduled(ctx context.Context, name string, interval time.Duration, job func(context.Context) error) {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := job(ctx); err != nil && ctx.Err() == nil {
				log.Printf("%s: %v", name, err)
			}
			timer.Reset(interval)
		}
	}
}
func (a *admission) reconcileStale(ctx context.Context) error {
	_, err := a.db.ExecContext(ctx, `UPDATE log_entry SET timestamp_response=now(),result_status='error',
 settled_cost_micro_cents=0,cost_finalized=true,error_message='gateway reservation abandoned (stale)'
 WHERE result_status IS NULL AND request_id LIKE 'gw-%' AND cost_finalized
 AND timestamp_response IS NULL
 AND (request_id NOT LIKE 'gw-agent-%' OR NOT EXISTS (
  SELECT FROM agent_sessions s
  WHERE s.id=CASE WHEN pg_input_is_valid(classification_statistics #>> '{source,session_id}','bigint')
                  THEN (classification_statistics #>> '{source,session_id}')::bigint END
   AND s.status IN ('starting','running') AND COALESCE(s.error,'') NOT LIKE 'cancel_requested:%'))
 AND timestamp_request < now()-make_interval(mins=>$1)`, a.config.staleMinutes)
	return err
}

func (a *admission) finalizeUnsettled(ctx context.Context) error {
	for i := int64(0); i < a.config.finalizeMax; i++ {
		res, err := a.db.ExecContext(ctx, `UPDATE log_entry le
   SET (settled_cost_micro_cents,classification_statistics)=(WITH priced AS MATERIALIZED (
   SELECT coalesce(logos_price_recorded_usage(le.id,le.model_id,le.provider_id,
                           coalesce(le.timestamp_response,le.timestamp_request),le.service_tier,le.result_status::text),
                   CASE WHEN EXISTS(
                           SELECT FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id
                           WHERE ut.log_entry_id=le.id AND tt.name='total_tokens' AND ut.token_count=0)
                        THEN 0 END) AS amount)
   SELECT CASE WHEN amount IS NOT NULL OR le.request_id LIKE 'gw-batch-%' THEN amount
               WHEN le.settled_cost_micro_cents>0 THEN le.settled_cost_micro_cents ELSE $2::bigint END,
          logos_merge_billing_metadata(le.classification_statistics,jsonb_build_object('issue',
               CASE WHEN le.request_id LIKE 'gw-batch-%' THEN CASE WHEN amount IS NULL THEN 'unknown_price' END
                    WHEN EXISTS(SELECT FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id
                                WHERE ut.log_entry_id=le.id AND tt.name='usage_estimated') THEN 'fallback_missing_usage'
                    WHEN amount IS NULL THEN
                       CASE WHEN le.classification_statistics #> '{billing,image_tool}' IS NOT NULL THEN
                                CASE WHEN le.classification_statistics #> '{billing,image_tool,quantities}'='{}'::jsonb
                                     THEN 'fallback_missing_usage' ELSE 'fallback_missing_price' END
                            WHEN EXISTS(SELECT FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id
                                        WHERE ut.log_entry_id=le.id AND tt.name<>'image_generation_request') THEN 'fallback_missing_price'
                            ELSE 'fallback_missing_usage' END END))
   FROM priced),cost_finalized=true
   WHERE le.result_status='success' AND le.cost_finalized=false AND le.id=ANY(ARRAY(
    SELECT id FROM log_entry WHERE result_status='success' AND cost_finalized=false AND request_id LIKE 'gw-%'
    ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED))`, a.config.finalizeBatch, a.config.estimate())
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count < a.config.finalizeBatch {
			break
		}
	}
	return nil
}
