package maintenancelease

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
)

type interruptedLock struct {
	driver.Conn
	closed bool
}

func (s *interruptedLock) Driver() driver.Driver                        { return nil }
func (s *interruptedLock) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *interruptedLock) Close() error                                 { s.closed = true; return nil }
func (s *interruptedLock) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	// The server may have taken the advisory lock before the reply was interrupted.
	return nil, context.Canceled
}

func TestInterruptedAcquisitionDiscardsTheSession(t *testing.T) {
	session := &interruptedLock{}
	db := sql.OpenDB(session)
	defer db.Close()
	held, err := WithPair(t.Context(), db, 39, func(*sql.Conn) error {
		t.Fatal("entered maintenance after an interrupted lock query")
		return nil
	})
	if held || !errors.Is(err, context.Canceled) || !session.closed || db.Stats().Idle != 0 {
		t.Fatalf("held=%t err=%v closed=%t idle=%d", held, err, session.closed, db.Stats().Idle)
	}
}
