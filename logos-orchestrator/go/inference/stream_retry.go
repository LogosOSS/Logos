package inference

import (
	"context"
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/worker"
)

type streamConsumer = func([]byte, int, string) error
type streamAttempt func(context.Context, int, streamConsumer) error

func streamRetrySettings() (int, time.Duration) {
	retries, backoff := 3, time.Second
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("LOGOSNODE_PRETOKEN_RETRIES"))); err == nil {
		retries = max(1, n)
	}
	if s, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("LOGOSNODE_PRETOKEN_RETRY_BACKOFF_S")), 64); err == nil && s >= 0 && s < float64(math.MaxInt64)/float64(time.Second) {
		backoff = time.Duration(s * float64(time.Second))
	}
	return retries, backoff
}

func (s *streamResponse) streamWithRetry(ctx context.Context, first *worker.WarmLease, model string, tokens int, params map[string]any, idle time.Duration, effort *effortAttempt) error {
	retries, backoff := streamRetrySettings()
	return retryBeforeBytes(ctx, idle, backoff, retries, func(ctx context.Context, index int, sink streamConsumer) error {
		lane := first
		if index > 0 {
			var err error
			lane, err = first.Recheck(ctx, model, tokens)
			if err != nil {
				return err
			}
		}
		defer lane.Release()
		params["lane_id"] = lane.Lane
		return effort.stream(func(receive streamConsumer) error {
			return s.dispatch(ctx, lane, params, idle, receive)
		}, sink)
	}, s.consume)
}

func (s *streamResponse) dispatch(ctx context.Context, lane *worker.WarmLease, params map[string]any, idle time.Duration, receive streamConsumer) error {
	timing, err := lane.StreamHTTP(ctx, params, idle, func(chunk worker.StreamChunk) error {
		// Effort negotiation can hold a rejected body and retry it. Such
		// chunks never contribute to the delivered response.
		if len(chunk.Data) > 0 && chunk.Status < 400 {
			s.usage.chunkAt = chunk.Arrived
		}
		return receive(chunk.Data, chunk.Status, chunk.Media)
	})
	if !timing.Sent.IsZero() {
		s.recordTiming(ctx, timing, err)
	}
	return err
}

// Only a successful dispatch replaces the previous attempt. On success
// the last byte ends provider time, even if stream_end arrives much later.
func (s *streamResponse) recordTiming(ctx context.Context, timing worker.StreamTiming, err error) {
	s.usage.called = &timing.Sent
	s.usage.returned = &timing.Ended
	if !s.usage.chunkAt.IsZero() && (err == nil || clientClosed(ctx, err)) {
		s.usage.returned = &s.usage.chunkAt
	}
}

// All attempts and their backoff share the first-response budget. Once any
// upstream data arrives, an active long stream keeps its ordinary idle timer.
func retryBeforeBytes(parent context.Context, budget, backoff time.Duration, retries int, attempt streamAttempt, consume streamConsumer) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	deadline := time.AfterFunc(budget, func() { cancel(context.DeadlineExceeded) })
	defer deadline.Stop()
	observed := false
	consumerFailed := false
	receive := func(chunk []byte, status int, media string) error {
		if !observed && (len(chunk) > 0 || status >= 400) {
			observed = true
			if !deadline.Stop() {
				return context.DeadlineExceeded
			}
		}
		err := consume(chunk, status, media)
		if err != nil {
			consumerFailed = true
		}
		return err
	}
	for index := 0; ; index++ {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		err := attempt(ctx, index, receive)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		var provider *worker.StreamError
		if err == nil || index >= retries || observed || consumerFailed || errors.As(err, &provider) && provider.Status >= 400 {
			return err
		}
		delay := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			delay.Stop()
			return context.Cause(ctx)
		case <-delay.C:
		}
	}
}
