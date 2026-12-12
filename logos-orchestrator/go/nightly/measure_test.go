package nightly

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestRunningJobUsesCurrentWindowAndKeepsSupervisingAnOverrun(t *testing.T) {
	db := isolatedDB(t)
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", "UTC")
	ctx := t.Context()
	now := time.Date(2026, 10, 20, 7, 30, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `UPDATE maintenance_window SET window_start='05:00',window_end='08:00';
		UPDATE nightly_benchmarks SET enabled=true,last_run_window_revision=window_revision,last_run_date='2026-10-20'`); err != nil {
		t.Fatal(err)
	}
	progress := &sampleProgress{completed: 4, total: 10, last: now}
	job := &manualJob{progress: progress}
	a := API{DB: db, manualState: manualState{jobs: map[int64]*manualJob{7: job}}}
	held, err := a.withCluster(ctx, true, func(cluster *sql.Conn) error {
		pairHeld, err := a.withPair(ctx, 39, func(lock *sql.Conn) error {
			x := execution{api: &a, pair: 39, cluster: cluster, lock: lock}
			checked := false
			check := func(want error, cutoff bool) {
				t.Helper()
				got := x.checkRunningJob(ctx, 7, now.Add(-16*time.Minute), now, &checked)
				if !errors.Is(got, want) || checked != cutoff {
					t.Fatalf("supervision returned %v (cutoff checked %t), want %v (%t)", got, checked, want, cutoff)
				}
			}
			check(nil, false)
			if _, err := db.ExecContext(ctx, "UPDATE maintenance_window SET window_end='07:15'"); err != nil {
				return err
			}
			check(stopped("window_closed_below_half"), true)
			checked = false
			progress.completed = 5
			check(nil, true)
			progress.last = now.Add(-5 * time.Minute)
			check(stopped("stalled"), true)
			job.progress = nil
			check(stopped("preparation_timeout"), true)
			if _, err := db.ExecContext(ctx, "UPDATE nightly_benchmarks SET enabled=false"); err != nil {
				return err
			}
			check(stopped("disabled"), true)
			return nil
		})
		if !pairHeld && err == nil {
			t.Fatal("could not secure the nightly pair")
		}
		return err
	})
	if err != nil || !held {
		t.Fatal("nightly cluster lease", held, err)
	}
}

func TestAwaitJobCancelsTheMeasurementAndWaitsForCleanup(t *testing.T) {
	jobCtx, cancelJob := context.WithCancel(t.Context())
	defer cancelJob()
	done := make(chan struct{})
	job := &manualJob{cancel: cancelJob, done: done}
	x := execution{api: &API{manualState: manualState{jobs: map[int64]*manualJob{7: job}}}}
	go func() {
		<-jobCtx.Done()
		close(done)
	}()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := x.awaitJob(ctx, 7, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("supervision returned before measurement cleanup")
	}
}
