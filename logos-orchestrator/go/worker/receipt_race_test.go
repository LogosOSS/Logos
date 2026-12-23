package worker

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"
)

// Pause a receipt after the worker has observed an active caller.
type pausedReceipt struct {
	context.Context
	inspected chan struct{}
	resume    chan struct{}
}

func (c *pausedReceipt) Err() error {
	err := c.Context.Err()
	if err == nil {
		close(c.inspected)
		<-c.resume
	}
	return err
}

func TestInProgressInferenceReceiptWinsConcurrentCancellation(t *testing.T) {
	for _, stop := range []string{"cancel", "timeout"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := NewRegistry(time.Minute)
				s := snapshotSession(t, r, "fixture")
				owner, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				ctx := &pausedReceipt{owner, make(chan struct{}), make(chan struct{})}
				call := newPendingCommand(ctx, "infer")
				s.pending["line"] = call
				sent := make(chan error, 1)
				const usage = `{"body":{"usage":{"total_tokens":12}}}`
				go func() {
					sent <- r.receive(s, Frame{Type: "command_result", ID: "line", Success: true, Result: json.RawMessage(usage)})
				}()
				<-ctx.inspected
				if stop == "timeout" {
					time.Sleep(2 * time.Second)
				} else {
					cancel()
				}
				var got Frame
				var err error
				done := make(chan struct{})
				go func() { defer close(done); got, err = s.awaitCommandResult(ctx, call) }()
				synctest.Wait()
				close(ctx.resume)
				if err := <-sent; err != nil {
					t.Fatal(err)
				}
				<-done
				if err != nil || !got.Success || string(got.Result) != usage || len(call.reply) != 0 {
					t.Fatalf("reply lost: result=%v err=%v unconsumed=%d", got.Success, err, len(call.reply))
				}
			})
		})
	}
}
