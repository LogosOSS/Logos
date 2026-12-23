// Package maintenancelease coordinates calibration and benchmark operations across processes.
package maintenancelease

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"
)

const ClusterLockID = 125500301

// A lock belongs to a single PostgreSQL session. Returning a connection with an
// uncertain unlock to the shared pool would let the next claimant inherit it.
func withAdvisory(ctx context.Context, db *sql.DB, acquire, release string, args []any, fn func(*sql.Conn) error) (bool, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var held bool
	if err = conn.QueryRowContext(ctx, acquire, args...).Scan(&held); err != nil {
		// A cancelled query can lose its reply after PostgreSQL acquired the lock.
		// Another borrower must never inherit that session.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return false, err
	}
	if !held {
		return false, nil
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		var unlocked bool
		if e := conn.QueryRowContext(clean, release, args...).Scan(&unlocked); e != nil || !unlocked {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return true, fn(conn)
}
func WithCluster(ctx context.Context, db *sql.DB, shared bool, fn func(*sql.Conn) error) (bool, error) {
	acquire, release := "SELECT pg_try_advisory_lock($1::bigint)", "SELECT pg_advisory_unlock($1::bigint)"
	if shared {
		acquire, release = "SELECT pg_try_advisory_lock_shared($1::bigint)", "SELECT pg_advisory_unlock_shared($1::bigint)"
	}
	return withAdvisory(ctx, db, acquire, release, []any{ClusterLockID}, fn)
}
func WithPair(ctx context.Context, db *sql.DB, pair int64, fn func(*sql.Conn) error) (bool, error) {
	return withAdvisory(ctx, db, "SELECT pg_try_advisory_lock($1::int,$2::int)", "SELECT pg_advisory_unlock($1::int,$2::int)", []any{ClusterLockID, pair}, fn)
}
func Held(ctx context.Context, conn *sql.Conn, pair int64) bool {
	var held bool
	class, obj, subID := int64(0), int64(ClusterLockID), 1
	if pair != 0 {
		class, obj, subID = ClusterLockID, pair, 2
	}
	e := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid() AND classid=$1::oid AND objid=$2::oid AND objsubid=$3 AND granted)`, class, obj, subID).Scan(&held)
	return e == nil && held
}
