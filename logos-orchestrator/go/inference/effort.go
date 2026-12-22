package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"logos.local/orchestrator/protocols"
	"logos.local/orchestrator/worker"
)

var effortLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}
var supportedEfforts = regexp.MustCompile(`(?i)(?:supported\s+(?:values|types|levels)\s*(?:are)?|expected\s+one\s+of)\s*:?\s*([^\n"]+)`)
var effortWord = regexp.MustCompile(`[a-z]+`)

type effortScale map[string]bool

func rejectedScale(body []byte) effortScale {
	text := strings.ToLower(string(body))
	if !strings.Contains(text, "effort") {
		return nil
	}
	match := supportedEfforts.FindStringSubmatch(text)
	if match == nil {
		return nil
	}
	accepted := effortScale{}
	for _, word := range effortWord.FindAllString(match[1], -1) {
		if slices.Contains(effortLevels, word) {
			accepted[word] = true
		}
	}
	return accepted
}

// Prefer the next higher supported level. If none fits, use the highest
// available level. Unknown levels follow the mapping for high.
func (s effortScale) level(value string) string {
	if len(s) == 0 || value == "none" || s[value] {
		return value
	}
	rank := slices.Index(effortLevels, value)
	if rank < 0 {
		rank = slices.Index(effortLevels, "high")
	}
	for _, level := range effortLevels[rank:] {
		if s[level] {
			return level
		}
	}
	for k := rank - 1; k >= 0; k-- {
		if s[effortLevels[k]] {
			return effortLevels[k]
		}
	}
	return value
}

// Template kwargs override the protocol fields. Apply the learned scale to
// every populated field but record only the effective effort.
func (s effortScale) apply(payload map[string]any) (string, bool) {
	effective, changed := "", false
	for _, path := range [][2]string{{"chat_template_kwargs", "reasoning_effort"}, {"", "reasoning_effort"}, {"reasoning", "effort"}, {"output_config", "effort"}} {
		fields := payload
		if path[0] != "" {
			fields, _ = payload[path[0]].(map[string]any)
		}
		raw, ok := fields[path[1]].(string)
		if !ok {
			continue
		}
		value := strings.ToLower(strings.TrimSpace(raw))
		if len(s) > 0 {
			value = s.level(value)
			if value != raw {
				fields[path[1]] = value
				changed = true
			}
		}
		if effective == "" {
			effective = value
		}
	}
	return effective, changed
}

type effortAttempt struct {
	scales  *sync.Map
	model   string
	payload map[string]any
	record  *requestRecord
	retried bool
}

func (a *API) prepareEffort(model string, payload map[string]any, rec *requestRecord) *effortAttempt {
	key := strings.ToLower(model)
	raw, _ := a.scales.Load(key)
	scale, _ := raw.(effortScale)
	rec.effort, _ = scale.apply(payload)
	return &effortAttempt{scales: &a.scales, model: key, payload: payload, record: rec}
}

func (a *effortAttempt) adapt(body []byte) bool {
	if a.retried || a.model == "" || a.record.effort == "" {
		return false
	}
	scale := rejectedScale(body)
	if len(scale) == 0 {
		return false
	}
	a.scales.Store(a.model, scale)
	a.record.effort, a.retried = scale.apply(a.payload)
	return a.retried
}

func providerFailure(status int, raw []byte) (int, []byte) {
	var body any
	if len(raw) > 0 && json.Unmarshal(raw, &body) != nil {
		body = string(raw)
	}
	status, out := protocols.NormalizeError(status, body)
	data, _ := json.Marshal(out)
	return status, data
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
			result.Status, result.Body = providerFailure(result.Status, result.Body)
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
				failure = &worker.StreamError{Status: status, Message: fmt.Sprintf("Provider HTTP %d", status)}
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
