package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestClaimRetriesPreserveTheOriginalWrite(t *testing.T) {
	for _, status := range []int{0, 408, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newAdmission(t).manager.w.core
				var first []byte
				c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					raw, err := io.ReadAll(req.Body)
					if err != nil || filepath.Base(req.URL.Path) != "claim_session" {
						t.Fatal(err, req.URL)
					}
					if first == nil {
						first = raw
						if status == 0 {
							return nil, io.ErrUnexpectedEOF
						}
						return response(status, nil), nil
					}
					var data record
					if !bytes.Equal(raw, first) || json.Unmarshal(raw, &data) != nil || stringAt(data, "_request_id") == "" || data["_issued_at"] == nil || data["memory_mb"] != 256.0 || data["session_id"] != 13.0 {
						t.Fatal("changed write receipt or claim")
					}
					return response(200, record{"id": 13}), nil
				})
				var row record
				if err := c.store(t.Context(), "claim_session", record{"session_id": 13, "memory_mb": 256}, true, &row); err != nil || idAt(row, "id") != 13 {
					t.Fatal(err, row)
				}
			})
		})
	}
}

func TestOnlyExpiredWriteStopsSupervision(t *testing.T) {
	for _, expired := range []bool{false, true} {
		c := newAdmission(t).manager.w.core
		ctx, stop := context.WithCancel(t.Context())
		c.expire = stop
		calls := 0
		c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			calls++
			res := response(409, nil)
			if expired {
				res.Header.Set("X-Logos-Worker-Error", "expired-write")
			}
			return res, nil
		})
		err := c.store(ctx, "transition_session", record{"session_id": 13, "target": "running"}, true, nil)
		if !statusIs(err, 409) || calls != 1 || (ctx.Err() != nil) != expired {
			t.Error(expired, err, calls, ctx.Err())
		}
		stop()
	}
}

func TestVolumeCleanupRetriesAtNextInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newAdmission(t).manager.w
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		calls := 0
		w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if filepath.Base(req.URL.Path) != "pending" {
				t.Fatal(req.URL)
			}
			calls++
			if calls == 1 {
				return response(503, nil), nil
			}
			stop()
			return response(200, []record{}), nil
		})
		runEvery(ctx, time.Second, w.cleanup)
		if calls != 2 {
			t.Fatal(calls)
		}
	})
}

func TestRegistrationReceiptAndResourceReports(t *testing.T) {
	a := newAdmission(t)
	w := a.manager.w
	w.sessions = a.manager
	release := w.sessions.holdMemory(64)
	defer release()
	w.memory = map[int64]int64{42: 17}
	w.memoryStamp = time.Now()
	step := 0
	w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		step++
		var body struct {
			Ready     bool
			Resources record
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		if filepath.Base(req.URL.Path) != "heartbeat" || body.Resources["held_mb"] != 64.0 || body.Resources["host_mb"] != 1024.0 || body.Resources["budget_mb"] != 512.0 || body.Resources["memory"].(map[string]any)["42"] != 17.0 || body.Ready != (step == 3 || step == 4) {
			t.Fatal(step, body)
		}
		switch step {
		case 1:
			return response(200, record{}), nil
		case 3:
			return nil, io.ErrUnexpectedEOF
		}
		return response(200, record{"last_contact": "ok"}), nil
	})
	for i, ready := range []bool{false, false, true, true, false} {
		if _, err := w.report(t.Context(), ready); (err != nil) != (i == 0 || i == 2) {
			t.Fatal(i, err)
		}
	}
}

func TestInvalidWorkerLimitsPreventStart(t *testing.T) {
	for _, key := range []string{"LOGOS_AGENT_SESSION_MEMORY_MB", "LOGOS_AGENT_PAUSE_ABOVE_LOAD"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("LOGOS_AGENT_START_BELOW_LOAD", "0.6")
			t.Setenv("LOGOS_AGENT_PAUSE_ABOVE_LOAD", "0.8")
			t.Setenv("LOGOS_AGENT_SESSION_MEMORY_MB", "512")
			t.Setenv(key, "0")
			if _, err := configuration(); err == nil {
				t.Fatal("invalid limit accepted")
			}
		})
	}
}
