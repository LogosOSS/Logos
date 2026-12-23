package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// All calls use the in-memory maintenance transport. Preserve the regular
// cordon, status and release handlers when testing a complete replacement.
func interceptReports(t *testing.T, answer func(context.Context, Record) (*http.Response, error)) {
	t.Helper()
	previous, ok := http.DefaultTransport.(maintenanceTransport)
	if !ok {
		t.Fatal("missing maintenance fixture")
	}
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/report") {
			return previous.RoundTrip(req)
		}
		defer req.Body.Close()
		var body Record
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["shared_key"] != "fixture-key" {
			t.Fatal("invalid report", err)
		}
		return answer(req.Context(), body)
	})
}

func reportReply(code int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func reportFixture(t *testing.T) change {
	t.Helper()
	return maintenanceFixture(t, func(call string) (int, string) {
		t.Fatalf("unexpected maintenance call %q", call)
		return 500, ""
	})
}

func failDeployment(t *testing.T, c change) {
	t.Helper()
	if err := c.finish("failed", "pull_failed", "download unavailable"); err != nil {
		t.Fatal(err)
	}
}

func restartOutcomeQueue() {
	cliOutcomes.Lock()
	defer cliOutcomes.Unlock()
	useReportDirectory("")
}

func TestCLIOutcomeWithoutDestination(t *testing.T) {
	for _, name := range []string{"missing key", "missing address", "core", "agent_worker"} {
		t.Run(name, func(t *testing.T) {
			c := reportFixture(t)
			switch name {
			case "missing key":
				t.Setenv("NODE_MANAGER_NODE_KEY", "")
			case "missing address":
				t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "")
			default:
				t.Setenv("NODE_MANAGER_KIND", name)
			}
			failDeployment(t, c)
			reportFinished(t.Context())
			if savedDrain(t, c)["reported_at"] != nil {
				t.Error("marked as reported without a destination")
			}
			cliOutcomes.Lock()
			defer cliOutcomes.Unlock()
			if cliOutcomes.directory == c.directory && len(cliOutcomes.entries) > 0 {
				t.Fatal("retained a report that this process cannot deliver")
			}
		})
	}
}

func TestCLIOutcomeRestartPreservesOldestFirst(t *testing.T) {
	c := reportFixture(t)
	var sent, want []string
	interceptReports(t, func(_ context.Context, body Record) (*http.Response, error) {
		sent = append(sent, body.stringValue("deployment_id"))
		return reportReply(200, `{"status":"accepted"}`)
	})
	for i := range 12 {
		id := fmt.Sprintf("order-%02d", 11-i)
		want = append(want, id)
		r := newRecord(c.directory, id, "v2", "test")
		r["requested_at"] = fmt.Sprintf("2000-01-01T00:00:%02dZ", i)
		r["phase"], r["outcome"], r["finished_at"] = "done", "succeeded", utcNow()
		if err := saveRecord(c.directory, r); err != nil {
			t.Fatal(err)
		}
	}
	reportFinished(t.Context())
	reportFinished(t.Context())
	if !slices.Equal(sent, want) {
		t.Fatalf("out-of-order reports: %v", sent)
	}
}

func TestCLIOutcomeStopBeforeOrDuringDelivery(t *testing.T) {
	for _, stage := range []string{"before", "in flight", "accepted"} {
		t.Run(stage, func(t *testing.T) {
			c := reportFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			interceptReports(t, func(_ context.Context, _ Record) (*http.Response, error) {
				calls++
				if calls == 1 && stage != "before" {
					cancel()
					if stage == "in flight" {
						return nil, context.Canceled
					}
				}
				return reportReply(200, `{"status":"accepted"}`)
			})
			failDeployment(t, c)
			if stage == "before" {
				cancel()
			}
			reportFinished(ctx)
			recorded := savedDrain(t, c)["reported_at"] != nil
			if recorded != (stage == "accepted") {
				t.Errorf("acknowledgement state after stop: %t", recorded)
			}
			if stage == "before" && calls != 0 {
				t.Fatal("sent despite stop")
			}
			restartOutcomeQueue()
			reportFinished(t.Context())
			expected := 1
			if stage == "in flight" {
				expected = 2
			}
			if calls != expected || savedDrain(t, c)["reported_at"] == nil {
				t.Errorf("%d deliveries after restart, expected %d", calls, expected)
			}
		})
	}
}

func TestCLIOutcomeRetriesAfterDeliveryFailure(t *testing.T) {
	for _, problem := range []string{"offline", "timeout", "empty response", "rate limited", "service unavailable"} {
		t.Run(problem, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := reportFixture(t)
				t.Setenv("NODE_MANAGER_ORCHESTRATOR_TIMEOUT_S", "3")
				calls := 0
				interceptReports(t, func(ctx context.Context, _ Record) (*http.Response, error) {
					calls++
					if calls == 1 {
						switch problem {
						case "offline":
							return nil, errors.New("offline")
						case "timeout":
							<-ctx.Done()
							return nil, ctx.Err()
						case "empty response":
							return reportReply(200, "")
						case "rate limited":
							return reportReply(429, "{}")
						case "service unavailable":
							return reportReply(503, "{}")
						}
					}
					return reportReply(200, `{"status":"accepted"}`)
				})
				var logs bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(previous)
				failDeployment(t, c)
				before := time.Now()
				reportFinished(t.Context())
				var wait time.Duration
				if problem == "timeout" {
					wait = 3 * time.Second
				}
				if time.Since(before) != wait || calls != 1 || savedDrain(t, c)["reported_at"] != nil {
					t.Fatal("unexpected blocking or acknowledgement")
				}
				if !strings.Contains(logs.String(), "not reported") || !strings.Contains(logs.String(), "15s") {
					t.Error("missing delivery failure or retry delay")
				}
				time.Sleep(14 * time.Second)
				reportFinished(t.Context())
				if calls != 1 {
					t.Fatal("premature retry")
				}
				time.Sleep(time.Second)
				reportFinished(t.Context())
				reportFinished(t.Context())
				r := savedDrain(t, c)
				if calls != 2 || r["reported_at"] == nil || r["outcome"] != "failed" || r["failure"] != "pull_failed" {
					t.Fatal("lost, duplicated or changed outcome", calls)
				}
			})
		})
	}
}

func TestCLIOutcomeAfterWorkerReplacement(t *testing.T) {
	for _, tc := range []struct {
		name            string
		tracked, worker int
		outcome         string
		expected        any
	}{
		{"orchestrator count", 2, 1, "succeeded", 2.0},
		{"overlapping counts", 4, 4, "succeeded", 4.0},
		{"worker count", 0, 3, "succeeded", 3.0},
		{"reconnect failure", 1, 1, "rolled_back", 1.0},
		{"unchanged", 0, 0, "unchanged", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t.Setenv("CONFIG_HASH", "worker one")
				t.Setenv("NODE_MANAGER_SERVICE", "worker")
				t.Setenv("RUNNING", "true")
				t.Setenv("FAIL_SWAP", "no")
				t.Setenv("NODE_MANAGER_RECONNECT_TIMEOUT_S", "5")
				polls := 0
				c := maintenanceNode(t, drainRuntime, func(call string) (int, string) {
					switch call {
					case "cordon":
						polls++
						if polls == 1 {
							return 200, fmt.Sprintf(`{"status":"granted","in_flight":{"orchestrator":%d,"worker":%d}}`, tc.tracked, tc.worker)
						}
						return 200, `{"status":"granted","drained":true,"session_id":"old"}`
					case "status":
						if tc.outcome == "rolled_back" {
							return 200, `{"online":false}`
						}
						return 200, `{"online":true,"session_id":"new","first_status_received":true}`
					case "release":
						return 200, "{}"
					default:
						t.Fatalf("unexpected maintenance action %s", call)
						return 500, ""
					}
				})
				t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
				if tc.outcome == "unchanged" {
					c.Record["tag"] = "v1"
				}
				var reports []Record
				interceptReports(t, func(_ context.Context, body Record) (*http.Response, error) {
					reports = append(reports, body)
					return reportReply(200, `{"status":"accepted"}`)
				})
				r := runWorkerReplacement(t, c)
				if r["outcome"] != tc.outcome || r["reported_at"] != nil || len(reports) > 0 {
					t.Fatal("unexpected ending", r["outcome"])
				}
				reportFinished(t.Context())
				reportFinished(t.Context())
				if len(reports) != 1 || savedDrain(t, c)["reported_at"] == nil {
					t.Fatal("expected exactly one acknowledged report")
				}
				body := reports[0]
				for _, field := range []string{"tag", "outcome", "failure", "message"} {
					if v, ok := body[field]; !ok || v != r[field] {
						t.Error("wrong report field", field)
					}
				}
				if body["deployment_id"] != "order" || body["drained_requests"] != tc.expected {
					t.Error("wrong deployment or workload")
				}
				if tc.outcome == "rolled_back" && body["failure"] != "verify_failed" {
					t.Error("missing reason for rollback")
				}
				if tc.outcome == "unchanged" {
					if polls != 0 || body["drain_seconds"] != nil {
						t.Error("drain on unchanged worker")
					}
				} else if polls != 2 || body["drain_seconds"] != 5.0 {
					t.Error("wrong drain duration")
				}
			})
		})
	}
}

func TestCLIOutcomeWithoutDrainLimitsFreeText(t *testing.T) {
	c := reportFixture(t)
	t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "false")
	if err := configuredEngine(false).drain(t.Context(), c); err != nil || c.Record["phase"] != "swapping" {
		t.Fatal("unexpected drain", err)
	}
	c.Record["requested_by"] = strings.Repeat("ü", 1000)
	if err := c.finish("succeeded", "", strings.Repeat("界", 5000)); err != nil {
		t.Fatal(err)
	}
	var got Record
	interceptReports(t, func(_ context.Context, body Record) (*http.Response, error) {
		got = body
		return reportReply(200, `{"status":"accepted"}`)
	})
	reportFinished(t.Context())
	if got["outcome"] != "succeeded" || got["message"] != strings.Repeat("界", 1500) || got["requested_by"] != strings.Repeat("ü", 300) {
		t.Error("incorrect text limits")
	}
	for _, key := range []string{"drained_requests", "drain_seconds"} {
		if value, ok := got[key]; !ok || value != nil {
			t.Error("expected explicit null", key)
		}
	}
}

func TestCLIOutcomeScansOnceAndRecoversAfterRestart(t *testing.T) {
	c := reportFixture(t)
	var sent []string
	interceptReports(t, func(_ context.Context, body Record) (*http.Response, error) {
		sent = append(sent, body.stringValue("deployment_id"))
		return reportReply(200, `{"status":"accepted"}`)
	})
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	reportFinished(t.Context()) // Still running.
	// Detect a full store read, even if it would not send an extra report.
	var logs bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(writer)
	if err := os.WriteFile(filepath.Join(c.directory, "sentinel.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}

	// A terminal file unknown to the running queue is discovered only at startup.
	for _, id := range []string{"missed", "expired", "acknowledged", "web"} {
		r := newRecord(c.directory, id, "v2", "test")
		r["phase"], r["outcome"], r["finished_at"] = "done", "succeeded", utcNow()
		switch id {
		case "expired":
			r["finished_at"] = time.Now().Add(-time.Hour - time.Second).Format(time.RFC3339)
		case "acknowledged":
			r["reported_at"] = utcNow()
		case "web":
			r["from_logos"] = true
		}
		if err := saveRecord(c.directory, r); err != nil {
			t.Fatal(err)
		}
	}
	failDeployment(t, c)
	for range 3 {
		reportFinished(t.Context())
	}
	if strings.Contains(logs.String(), "sentinel") || !slices.Equal(sent, []string{"order"}) {
		t.Fatal("unexpected rescan or duplicate", sent)
	}
	restartOutcomeQueue()
	reportFinished(t.Context())
	if !strings.Contains(logs.String(), "sentinel") || !slices.Equal(sent, []string{"order", "missed"}) {
		t.Fatal("unexpected restart reports", sent)
	}
}

func TestCLIOutcomeWaitsForPublishedRecord(t *testing.T) {
	c := reportFixture(t)
	var sent []string
	interceptReports(t, func(_ context.Context, body Record) (*http.Response, error) {
		sent = append(sent, body.stringValue("outcome"))
		return reportReply(200, `{"status":"accepted"}`)
	})
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	reportFinished(t.Context())
	c.Record["invalid"] = make(chan int) // Fail JSON encoding before the rename.
	if err := c.finish("succeeded", "", "ready"); err == nil {
		t.Fatal("expected save to fail")
	}
	reportFinished(t.Context())
	c.Record = savedDrain(t, c)
	if len(sent) != 0 || c.Record["reported_at"] != nil {
		t.Fatal("reported an unpublished outcome", sent)
	}
	failDeployment(t, c)
	reportFinished(t.Context())
	if !slices.Equal(sent, []string{"failed"}) {
		t.Fatal("lost the published outcome", sent)
	}
}

func TestCLIOutcomeWhenDirectoryCannotBeReadAfterRename(t *testing.T) {
	c := reportFixture(t)
	var sent []string
	interceptReports(t, func(_ context.Context, body Record) (*http.Response, error) {
		sent = append(sent, body.stringValue("deployment_id"))
		return reportReply(200, `{"status":"accepted"}`)
	})
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	reportFinished(t.Context()) // Complete the startup scan before the deployment finishes.
	// Allow the rename but block opening the directory for sync. Privileged users can still sync.
	if err := os.Chmod(c.directory, 0300); err != nil {
		t.Fatal(err)
	}
	err := c.finish("succeeded", "", "ready")
	if restoreErr := os.Chmod(c.directory, 0700); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err != nil {
		if !errors.Is(err, os.ErrPermission) {
			t.Fatal(err)
		}
		recordError(t.Context(), c, engine{}, err)
	}
	reportFinished(t.Context())
	reportFinished(t.Context())
	if !slices.Equal(sent, []string{"order"}) || savedDrain(t, c)["reported_at"] == nil {
		t.Fatal("expected one acknowledged report without a restart", sent)
	}
}

func TestCLIOutcomeBackoffAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := reportFixture(t)
		calls := 0
		interceptReports(t, func(context.Context, Record) (*http.Response, error) {
			calls++
			return reportReply(503, "{}")
		})
		failDeployment(t, c)
		start := time.Now()
		reportFinished(t.Context())
		for i, delay := range []time.Duration{15, 30, 60, 120, 240, 300, 300} {
			time.Sleep((delay - 1) * time.Second)
			reportFinished(t.Context())
			if calls != i+1 {
				t.Fatal("premature retry", calls)
			}
			time.Sleep(time.Second)
			reportFinished(t.Context())
			if calls != i+2 {
				t.Fatal("missing retry", calls)
			}
		}
		time.Sleep(time.Hour + time.Second - time.Since(start))
		reportFinished(t.Context())
		if calls != 8 || savedDrain(t, c)["reported_at"] != nil {
			t.Fatal("reported stale outcome")
		}
	})
}

func TestCLIOutcomeRestartAfterRefusalOrUnavailableService(t *testing.T) {
	for _, code := range []int{404, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := reportFixture(t)
				calls := 0
				interceptReports(t, func(context.Context, Record) (*http.Response, error) {
					calls++
					if calls == 1 {
						return reportReply(code, "{}")
					}
					return reportReply(200, `{"status":"accepted"}`)
				})
				failDeployment(t, c)
				reportFinished(t.Context())
				if code == 404 {
					time.Sleep(30 * time.Minute)
				}
				reportFinished(t.Context())
				if calls != 1 || savedDrain(t, c)["reported_at"] != nil {
					t.Fatal("unexpected repeat or acknowledgement")
				}
				restartOutcomeQueue()
				reportFinished(t.Context())
				if calls != 2 || savedDrain(t, c)["reported_at"] == nil {
					t.Fatal("missing redelivery after restart")
				}
			})
		})
	}
}

func TestCLIOutcomeRetryBecomesDueDuringEarlierDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := reportFixture(t)
		reportFinished(t.Context())
		other := change{c.directory, newRecord(c.directory, "second", "v2", "test")}
		failDeployment(t, c)
		failDeployment(t, other)
		var sent []string
		interceptReports(t, func(_ context.Context, body Record) (*http.Response, error) {
			sent = append(sent, body.stringValue("deployment_id"))
			// The second failure postpones its deadline by five seconds. Delivering
			// the first retry then consumes exactly the remaining five seconds.
			switch len(sent) {
			case 1:
				return reportReply(503, "{}")
			case 2:
				time.Sleep(5 * time.Second)
				return reportReply(503, "{}")
			case 3:
				time.Sleep(5 * time.Second)
			}
			return reportReply(200, `{"status":"accepted"}`)
		})
		reportFinished(t.Context())
		time.Sleep(10 * time.Second)
		reportFinished(t.Context())
		if !slices.Equal(sent, []string{"order", "second", "order", "second"}) {
			t.Fatal("missed a due delivery", sent)
		}
	})
}
