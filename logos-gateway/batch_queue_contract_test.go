package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLocalBatchContract(t *testing.T) {
	const line = `{"custom_id":"one","method":"POST","url":"/v1/responses","body":{"model":"demo"}}`
	const creation = `{"endpoint":"/v1/responses","completion_window":"24h"}`
	catalog := map[string]batchModel{"demo": {name: "demo"}}
	endpoint, count, err := validateQueueInput([]byte(line+"\n\n"+strings.Replace(line, "one", "two", 1)), parseObject([]byte(creation)), catalog)
	if err != nil || endpoint != "responses" || count != 2 {
		t.Fatalf("invalid batch summary: %s %d %v", endpoint, count, err)
	}
	for _, tc := range []struct{ name, input, request, code string }{
		{"endpoint omitted", line, `{"completion_window":"24h"}`, "invalid_request_error"},
		{"window omitted", line, `{"endpoint":"/v1/responses"}`, "invalid_request_error"},
		{"window too short", line, strings.Replace(creation, "24h", "1h", 1), "invalid_request_error"},
		{"unsupported endpoint", line, strings.Replace(creation, "responses", "files", 1), "unsupported_batch_endpoint"},
		{"different endpoint", line, strings.Replace(creation, "responses", "embeddings", 1), "invalid_batch_line"},
		{"different method", strings.Replace(line, "POST", "GET", 1), creation, "invalid_batch_line"},
		{"missing method", strings.Replace(line, `"method":"POST",`, "", 1), creation, "invalid_batch_line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := validateQueueInput([]byte(tc.input), parseObject([]byte(tc.request)), catalog)
			checkBatchFailure(t, err, 400, tc.code)
		})
	}
	_, _, err = validateQueueInput([]byte(line), parseObject([]byte(creation)), nil)
	checkBatchFailure(t, err, 403, "model_not_permitted")
}

func TestBatchObjectSummary(t *testing.T) {
	b := batchOwner{kind: "batch", inputFile: "input", upstream: "batch-1", execution: "logos", data: parseObject([]byte(`{"created_at":10,"started_at":11,"finished_at":12,"total_requests":3,"completed_requests":2,"failed_requests":1,"endpoint":"/v1/responses","request_metadata":{"key":"value"},"status":"completed","output_file_id":"output"}`))}
	raw, err := json.Marshal(batchSummary(b))
	if err != nil {
		t.Fatal(err)
	}
	fields := parseObject(raw)
	for k, want := range map[string]string{"id": `"batch-1"`, "object": `"batch"`, "logos_execution": `"logos"`, "status": `"completed"`, "completion_window": `"24h"`, "input_file_id": `"input"`, "output_file_id": `"output"`, "error_file_id": "null", "endpoint": `"/v1/responses"`, "metadata": `{"key":"value"}`, "created_at": "10", "in_progress_at": "11", "completed_at": "12", "finalizing_at": "12", "cancelled_at": "null", "failed_at": "null"} {
		if string(fields[k]) != want {
			t.Errorf("%s=%s, want %s", k, fields[k], want)
		}
	}
	counts := parseObject(fields["request_counts"])
	if string(counts["total"]) != "3" || string(counts["completed"]) != "2" || string(counts["failed"]) != "1" {
		t.Fatal("request counts", counts)
	}
}

func TestBatchStopsNewLinesAfterCancellation(t *testing.T) {
	for _, lost := range []bool{false, true} {
		ctx, cancelLease := context.WithCancel(t.Context())
		admit, stop := context.WithCancel(ctx)
		b := queueLease{deadline: time.Now().Add(time.Hour)}
		slots := make(chan struct{}, 1)
		line := queueLine{"one", "/v1/responses", json.RawMessage(`{"model":"demo"}`)}
		calls := 0
		run := func(execution context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
			calls++
			stop()
			if lost {
				cancelLease()
			}
			if (execution.Err() != nil) != lost {
				t.Error("wrong in-flight cancellation")
			}
			return 200, []byte(`{"ok":true}`), nil
		}
		g := &Gateway{}
		reply, err := g.runQueueLine(ctx, admit, b, line, slots, run)
		if err != nil || (reply == nil) != lost || reply != nil && (reply.status != 200 || string(reply.body) != `{"ok":true}`) {
			t.Errorf("lease lost=%t: reply=%v err=%v", lost, reply, err)
		}
		if reply, err = g.runQueueLine(ctx, admit, b, line, slots, run); err != nil || reply != nil || calls != 1 || len(slots) != 0 {
			t.Errorf("started line after cancellation or retained capacity: %d calls, %d slots", calls, len(slots))
		}
		stop()
		cancelLease()
	}
}
