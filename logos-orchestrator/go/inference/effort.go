package inference

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"logos.local/gateway/effort"
	"logos.local/orchestrator/worker"
)

type effortAttempt struct {
	scales  *effort.Cache[string]
	model   string
	payload map[string]any
	record  *requestRecord
	retried bool
}

func (a *API) prepareEffort(model string, payload map[string]any, rec *requestRecord) *effortAttempt {
	key := strings.ToLower(model)
	scale := a.scales.Load(key)
	rec.effort, _ = scale.Apply(payload)
	return &effortAttempt{scales: &a.scales, model: key, payload: payload, record: rec}
}

func (a *effortAttempt) adapt(body []byte) bool {
	if a.retried || a.model == "" || a.record.effort == "" {
		return false
	}
	scale := effort.Rejection(body)
	if len(scale) == 0 {
		return false
	}
	a.scales.Learn(a.model, scale)
	a.record.effort, a.retried = scale.Apply(a.payload)
	return a.retried
}

var errInvalidWorkerResponse = errors.New("Invalid worker response")

func (a *effortAttempt) infer(call func() (worker.Frame, error)) (laneReply, error) {
	for {
		frame, err := call()
		if err != nil {
			return laneReply{}, err
		}
		if !frame.Success {
			if workerTimedOut(frame.StatusCode, frame.Error) {
				return laneReply{}, context.DeadlineExceeded
			}
			return laneReply{}, errors.New("Worker inference failed")
		}
		var result laneReply
		if json.Unmarshal(frame.Result, &result) != nil || result.Status < 100 || result.Status > 599 || len(result.Body) == 0 {
			return laneReply{}, errInvalidWorkerResponse
		}
		if result.Status >= 400 {
			if a.adapt(result.Body) {
				continue
			}
			result.normalizeFailure()
		}
		return result, nil
	}
}

// A worker can report a failed HTTP request in chunks or in the final frame.
// Only error bodies are buffered. Successful stream bytes pass straight through.
func (a *effortAttempt) stream(call func(streamConsumer) error, consume streamConsumer) error {
	for {
		var failure *worker.StreamError
		started := false
		err := call(func(chunk []byte, status int, media string) error {
			if status >= 400 && status <= 599 && failure == nil {
				failure = &worker.StreamError{Status: status}
			}
			if failure != nil {
				if len(failure.Body)+len(chunk) > 1<<20 {
					failure.Body = nil
					return failure
				}
				failure.Body = append(failure.Body, chunk...)
				return nil
			}
			if len(chunk) > 0 {
				started = true
			}
			return consume(chunk, status, media)
		})
		if failure == nil && !errors.As(err, &failure) {
			return err
		}
		if failure.Status < 400 || failure.Status > 599 || started {
			return failure
		}
		if !a.adapt(failure.Body) {
			return failure
		}
	}
}
