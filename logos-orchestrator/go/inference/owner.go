package inference

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"time"
)

// RequestOwner holds a session-level advisory lock on a dedicated PostgreSQL
// connection for the entire serving lifetime. PostgreSQL releases it on crash.
type RequestOwner struct {
	ID      int64
	db      *sql.DB
	session *sql.Conn
}

// Liquibase runs in the webservice, which can start alongside the orchestrator.
// Wait for its schema before claiming requests, including on an empty database.
func waitForOwnerSchema(ctx context.Context, conn *sql.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Minute)
	defer cancel()
	for {
		var ready bool
		err := conn.QueryRowContext(ctx, `SELECT to_regclass('providers') IS NOT NULL AND EXISTS (
            SELECT FROM pg_catalog.pg_attribute
            WHERE attrelid=to_regclass('log_entry') AND attname='orchestrator_owner' AND NOT attisdropped
        )`).Scan(&ready)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func ClaimRequestOwner(ctx context.Context, dsn string) (*RequestOwner, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxIdleConns(0)
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	owner := &RequestOwner{db: db, session: conn}
	if err := waitForOwnerSchema(ctx, conn); err != nil {
		owner.Close()
		return nil, fmt.Errorf("waiting for webservice migration of log_entry.orchestrator_owner: %w", err)
	}
	var legacy int
	if err = conn.QueryRowContext(ctx, "SELECT count(*) FROM providers WHERE lower(provider_type::text)='ollama'").Scan(&legacy); err != nil || legacy > 0 {
		owner.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%d legacy ollama provider rows require reconfiguration before startup", legacy)
	}
	for {
		var key [8]byte
		rand.Read(key[:])
		owner.ID = int64(binary.BigEndian.Uint64(key[:]) | (1 << 63))
		var held bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1::bigint)", owner.ID).Scan(&held); err != nil {
			owner.Close()
			return nil, err
		}
		if held {
			return owner, nil
		}
	}
}

func (o *RequestOwner) Close() {
	o.session.Close()
	o.db.Close()
}

// Earlier releases had no owner token. Allow those rows one day or their
// configured request timeout before settlement during a rolling upgrade.
func (o *RequestOwner) Recover(ctx context.Context, db *sql.DB) error {
	result, err := db.ExecContext(ctx, `WITH owners AS MATERIALIZED (
 SELECT DISTINCT orchestrator_owner AS id FROM log_entry
 WHERE result_status IS NULL AND timestamp_response IS NULL AND orchestrator_owner IS NOT NULL AND orchestrator_owner<>$1
 ), expired AS MATERIALIZED (SELECT id FROM owners WHERE pg_try_advisory_xact_lock(id))
 UPDATE log_entry SET result_status='error',timestamp_response=clock_timestamp(),
 error_message=coalesce(error_message,'Orchestrator restarted before the request finished')
 WHERE result_status IS NULL AND timestamp_response IS NULL AND (request_id IS NULL OR request_id NOT LIKE 'gw-%')
 AND (orchestrator_owner IN (SELECT id FROM expired) OR (orchestrator_owner IS NULL AND
 timestamp_request < now() - greatest(interval '1 day', coalesce(timeout_s,0) * interval '1 second')))`, o.ID)
	if err != nil {
		return err
	}
	if closed, err := result.RowsAffected(); err == nil && closed > 0 {
		log.Printf("Closed %d request log(s) left by stopped orchestrators", closed)
	}
	return nil
}

// TryRecover bounds reporting work independently of the connection that owns
// live requests. Watch retries failed sweeps without delaying startup indefinitely.
func (o *RequestOwner) TryRecover(ctx context.Context, db *sql.DB) {
	recovery, done := context.WithTimeout(ctx, 10*time.Second)
	defer done()
	if err := o.Recover(recovery, db); err != nil && ctx.Err() == nil {
		log.Print("cannot reconcile abandoned inference requests")
	}
}

func (o *RequestOwner) Watch(ctx context.Context, db *sql.DB, cancel context.CancelCauseFunc) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	nextRecovery := time.Now().Add(time.Minute)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		ping, stop := context.WithTimeout(ctx, 4*time.Second)
		err := o.session.PingContext(ping)
		stop()
		if err != nil {
			if ctx.Err() == nil {
				cancel(errors.New("lost database connection owning in-flight requests"))
			}
			return
		}
		if time.Now().Before(nextRecovery) {
			continue
		}
		o.TryRecover(ctx, db)
		nextRecovery = time.Now().Add(time.Minute)
	}
}
