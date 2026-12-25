package inference

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"logos.local/orchestrator/worker"
)

func TestPreByteFailureCanBeRetriedOnceBeforeAContinuingStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls, received := 0, ""
		err := retryBeforeBytes(t.Context(), 2*time.Second, 100*time.Millisecond, 3, func(ctx context.Context, index int, sink streamConsumer) error {
			calls++
			if index == 0 {
				return &worker.StreamError{Message: "worker lost its lane"}
			}
			if err := sink([]byte("first"), 200, "text/event-stream"); err != nil {
				return err
			}
			time.Sleep(4 * time.Second)
			if err := ctx.Err(); err != nil {
				return err
			}
			return sink([]byte("last"), 200, "text/event-stream")
		}, func(p []byte, _ int, _ string) error { received += string(p); return nil })
		if err != nil || received != "firstlast" || calls != 2 {
			t.Fatalf("calls=%d body=%q err=%v", calls, received, err)
		}
	})
}

func TestStreamRetryStopsOnProviderErrorsOrReceivedBytes(t *testing.T) {
	transport := errors.New("connection closed")
	for _, tc := range []struct {
		name           string
		data           string
		status         int
		providerStatus int
		failConsumer   bool
	}{
		{"typed upstream rejection", "", 0, 403, false},
		{"HTTP failure before body", "", 503, 0, false},
		{"incomplete SSE prefix", "da", 200, 0, false},
		{"consumer failure", "", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryBeforeBytes(t.Context(), time.Second, 0, 3, func(_ context.Context, _ int, sink streamConsumer) error {
				calls++
				if tc.providerStatus != 0 {
					return &worker.StreamError{Message: "provider", Status: tc.providerStatus}
				}
				if err := sink([]byte(tc.data), tc.status, ""); err != nil {
					return err
				}
				return transport
			}, func([]byte, int, string) error {
				if tc.failConsumer {
					return transport
				}
				return nil
			})
			if calls != 1 || err == nil {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestStreamRetriesShareBudgetAndRespectCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		err := retryBeforeBytes(t.Context(), time.Second, 600*time.Millisecond, 8, func(_ context.Context, _ int, _ streamConsumer) error {
			calls++
			return worker.ErrOffline
		}, nil)
		if !errors.Is(err, context.DeadlineExceeded) || calls != 2 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		calls = 0
		err = retryBeforeBytes(ctx, time.Hour, time.Minute, 3, func(context.Context, int, streamConsumer) error {
			calls++
			cancel()
			return worker.ErrOffline
		}, nil)
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
	calls := 0
	err := retryBeforeBytes(t.Context(), time.Minute, 0, 3, func(context.Context, int, streamConsumer) error { calls++; return worker.ErrOffline }, nil)
	if !errors.Is(err, worker.ErrOffline) || calls != 4 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestPreByteRetrySettings(t *testing.T) {
	for _, tc := range []struct {
		n, s  string
		wantN int
		wantS time.Duration
	}{
		{"", "", 3, time.Second}, {" 2 ", "0.25", 2, 250 * time.Millisecond}, {"0", "0", 1, 0}, {"-4", "-1", 1, time.Second}, {"bad", "NaN", 3, time.Second}, {"", "inf", 3, time.Second},
	} {
		t.Setenv("LOGOSNODE_PRETOKEN_RETRIES", tc.n)
		t.Setenv("LOGOSNODE_PRETOKEN_RETRY_BACKOFF_S", tc.s)
		n, s := streamRetrySettings()
		if n != tc.wantN || s != tc.wantS {
			t.Errorf("%q %q: %d %v", tc.n, tc.s, n, s)
		}
	}
}
