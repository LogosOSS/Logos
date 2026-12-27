package nightly

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Run shares the configured maintenance window with calibration. Each service
// replica may run this loop; PostgreSQL elects one scheduler for a wave.
func (a *API) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if e := a.cycle(ctx, time.Now()); e != nil && ctx.Err() == nil {
			slog.Error("nightly maintenance cycle", "error", e)
		}
		timer := time.NewTimer(15 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (a *API) cycle(ctx context.Context, now time.Time) error {
	_, err := a.withCluster(ctx, false, func(c *sql.Conn) error {
		w, e := a.readWindow(ctx)
		if e != nil {
			return e
		}
		start, end, e := w.bounds(now)
		if e != nil {
			return e
		}
		rows, e := a.schedules(ctx, false)
		if e != nil {
			return e
		}
		for _, s := range rows {
			if s.recovery != nil || !slices.Contains([]string{"continuing", "running", capacityWaiting}, s.state) {
				continue
			}
			if s.enabled && s.day == start.Format(time.DateOnly) && s.lastRevision == s.revision && now.Before(end) {
				continue
			}
			state := "completed"
			switch {
			case !s.enabled:
				state = "disabled"
			case s.state == "running":
				state = "interrupted_recovered"
				s.report = append(s.report, data{"status": state, "reason": "Scheduler stopped before worker preparation."})
			case s.state == capacityWaiting:
				state = "capacity_deferred"
			}
			if !leaseHeld(ctx, c, 0) {
				return stopped("lease_lost")
			}
			if e = a.finishRound(ctx, s.pair, state, s.report, nil, nil, false); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err = a.deliver(ctx); err != nil {
		return err
	}
	if a.Registry == nil {
		return nil
	}
	if err = a.Registry.ReconcileCalibration(ctx); err != nil {
		return err
	}
	inWindow, e := a.canStart(ctx, now)
	if e != nil {
		return e
	}
	limit, e := nodeLimit()
	if e != nil {
		return e
	}
	var orphan bool
	if e = a.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM nightly_benchmarks WHERE recovery IS NOT NULL)").Scan(&orphan); e != nil {
		return e
	}
	active, e := a.activeBenchmarks(ctx, nil)
	if e != nil {
		return e
	}
	calibrationWait := false
	if !orphan && !active {
		calibrationWait, e = a.Registry.CalibrationTick(ctx, inWindow, limit)
		if e != nil {
			return e
		}
	}
	if !orphan && (!inWindow || calibrationWait || active) {
		return nil
	}
	_, e = a.withCluster(ctx, false, func(cluster *sql.Conn) error {
		var claimed bool
		if err := cluster.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM maintenance_calibration)").Scan(&claimed); err != nil {
			return err
		}
		if claimed || len(a.Registry.CalibratingProviders()) > 0 {
			return nil
		}
		rows, err := a.schedules(ctx, false)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.recovery == nil {
				continue
			}
			locked, err := a.recover(ctx, cluster, row, rows)
			if err != nil {
				var stop stopped
				if errors.As(err, &stop) && stop == "recovery_pending" {
					return nil
				}
				return err
			}
			if !locked {
				return nil
			}
		}
		if calibrationWait {
			return nil
		}
		return a.waves(ctx, cluster, limit)
	})
	return e
}

func (a *API) waves(ctx context.Context, cluster *sql.Conn, limit int) error {
	attempted, deferred := map[int64]bool{}, map[int64]bool{}
	for {
		now := time.Now()
		w, e := a.readWindow(ctx)
		if e != nil {
			return e
		}
		start, end, e := w.bounds(now)
		if e != nil {
			return e
		}
		if now.Before(start) || !now.Before(end) {
			return nil
		}
		active, e := a.activeBenchmarks(ctx, nil)
		if e != nil {
			return e
		}
		if active {
			return nil
		}
		if pending, err := a.benchmarksMustWait(ctx, true); err != nil || pending {
			return err
		}
		rows, e := a.schedules(ctx, false)
		if e != nil {
			return e
		}
		day := start.Format(time.DateOnly)
		free := slots()
		for _, row := range rows {
			if row.usesSlot(day) {
				free--
			}
		}
		var candidates []placement
		for _, row := range rows {
			if attempted[row.pair] || !row.claimable(now, day) || free <= 0 && !row.usesSlot(day) {
				continue
			}
			target, _, _, e := a.eligible(ctx, row.pair)
			if e != nil {
				var bad invalidInput
				if !errors.As(e, &bad) {
					return e
				}
				attempted[row.pair] = true
				if row.model == 0 || row.provider == 0 {
					if _, e = a.DB.ExecContext(ctx, "UPDATE nightly_benchmarks SET enabled=false WHERE model_provider_id=$1 AND NOT EXISTS(SELECT FROM model_provider WHERE id=$1)", row.pair); e != nil {
						return e
					}
				}
				if row.day != day {
					if e = a.saveJournal(ctx, row.pair, "unavailable", []data{{"status": "skipped", "reason": shortReason(bad)}}, nil); e != nil {
						return e
					}
				}
				continue
			}
			if !deferred[target.Provider] {
				candidates = append(candidates, placement{row.pair, target.Provider})
			}
		}
		blocks := workerBlocks(rows, candidates, day, free, limit)
		selected := map[int64]int64{}
		for _, block := range blocks[:min(limit, len(blocks))] {
			if len(block.members) == 0 {
				continue
			}
			id := block.members[0]
			attempted[id] = true
			if !leaseHeld(ctx, cluster, 0) {
				return stopped("lease_lost")
			}
			claimed, e := a.claim(ctx, w, day, id, block.provider, block.plan)
			if e != nil {
				return e
			}
			if claimed {
				selected[id] = block.provider
			}
		}
		if len(selected) == 0 {
			return nil
		}
		if err := runWave(ctx, selected, func(run context.Context, id int64) error {
			return a.runPair(run, cluster, id)
		}); err != nil {
			return err
		}
		rows, e = a.schedules(ctx, false)
		if e != nil {
			return e
		}
		for _, row := range rows {
			provider, ok := selected[row.pair]
			if !ok {
				continue
			}
			if row.state == "continuing" || row.recovery != nil {
				return nil
			}
			if row.state == capacityWaiting {
				deferred[provider] = true
			}
		}
	}
}

// A failed execution stops its siblings. Every worker must finish its own
// restoration before the scheduler releases the cluster lease.
func runWave(ctx context.Context, selected map[int64]int64, run func(context.Context, int64) error) error {
	wave, cancel := context.WithCancel(ctx)
	defer cancel()
	failures := make(chan error, len(selected))
	var group sync.WaitGroup
	for id := range selected {
		group.Go(func() {
			if err := run(wave, id); err != nil {
				cancel()
				failures <- err
			}
		})
	}
	group.Wait()
	close(failures)
	var combined error
	for err := range failures {
		combined = errors.Join(combined, err)
	}
	return combined
}

func (a *API) runPair(ctx context.Context, cluster *sql.Conn, id int64) error {
	locked, e := a.withPair(ctx, id, func(conn *sql.Conn) error {
		x := execution{api: a, pair: id, cluster: cluster, lock: conn}
		target, _, _, err := a.eligible(ctx, id)
		// The worker can lose its budget capability or become locked between
		// selection and this second check. Reuse the capacity retry path so
		// finishRound releases a fresh slot only if nothing was dispatched.
		var unavailable invalidInput
		rejectedBeforeStart := errors.As(err, &unavailable)
		x.target = target
		var search data
		var state string
		if err == nil {
			state, search, err = x.run(ctx)
		}
		if err != nil {
			var stop stopped
			var denial refused
			switch {
			case errors.As(err, &stop):
				state = string(stop)
			case errors.Is(err, context.Canceled):
				state = "interrupted_recovered"
			case rejectedBeforeStart, errors.As(err, &denial) && denial.reason == "nightly_gpu_budget":
				state = capacityWaiting
			default:
				state = "failed"
			}
			x.report = append(x.report, data{"status": state, "reason": shortReason(err)})
		}
		// A cancellation ends the measurement first. An independent bounded
		// context lets restoration finish while the same database leases are held.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
		defer cancel()
		return x.finish(cleanup, state, search)
	})
	if e == nil && !locked {
		return stopped("recovery_pending")
	}
	return e
}
