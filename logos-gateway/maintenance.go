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
		reservation:       accountingSetting("BUDGET_RESERVATION_MICRO_CENTS", 1000000, 0),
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
 AND settled_cost_micro_cents>0 AND timestamp_response IS NULL
 AND timestamp_request < now()-make_interval(mins=>$1)`, a.config.staleMinutes)
	return err
}

func (a *admission) finalizeUnsettled(ctx context.Context) error {
	for i := int64(0); i < a.config.finalizeMax; i++ {
		res, err := a.db.ExecContext(ctx, `UPDATE log_entry le
   SET settled_cost_micro_cents=coalesce(logos_price_usage(le.model_id,le.provider_id,
   coalesce(le.timestamp_response,le.timestamp_request),le.service_tier,
   (SELECT jsonb_object_agg(tt.name,ut.token_count) FROM usage_tokens ut JOIN token_types tt
    ON tt.id=ut.type_id WHERE ut.log_entry_id=le.id)),nullif($2::bigint,0)),cost_finalized=true
   WHERE le.result_status='success' AND le.cost_finalized=false AND le.id=ANY(ARRAY(
    SELECT id FROM log_entry WHERE result_status='success' AND cost_finalized=false AND request_id LIKE 'gw-%'
    ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED))`, a.config.finalizeBatch, a.config.reservation)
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
