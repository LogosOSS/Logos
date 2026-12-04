package worker

import (
	"context"
	"encoding/json"
	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/profiles"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type retryFixture struct {
	laneOpsFixture
	cleared atomic.Bool
}

func (s *retryFixture) ClearUnsupported(context.Context, int64, string) (bool, error) {
	return !s.cleared.Swap(true), nil
}

type retryProfiles struct{ liveProfileStore }

func (retryProfiles) Echo(context.Context, int64, map[string]profiles.Profile) (profiles.EchoResult, error) {
	return profiles.EchoResult{}, nil
}

func (retryProfiles) Load(ctx context.Context, id int64, names []string) (map[string]profiles.Profile, error) {
	return map[string]profiles.Profile{names[0]: {"sync_revision": json.RawMessage("2")}}, nil
}
func TestRetryRequiresAcknowledgedClearedProfileBeforeStarting(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.Profiles = retryProfiles{}
	ctx, peer := coldPeer(t, r)
	store := &retryFixture{}
	mux := http.NewServeMux()
	o := Operations{Registry: r, Store: store, Secret: "ops"}
	o.Routes(mux)
	// Inject the published state directly so unrelated background refreshes
	// cannot acknowledge the explicitly requested profile delivery.
	for {
		r.mu.Lock()
		s := r.sessions[7]
		ready := s != nil && s.HasStatus
		if ready {
			s.Configured = []string{"model"}
			s.Worker = "fixture"
			s.actions = map[string]bool{"sync_model_profiles": true}
			s.Runtime = coldRuntime(t, map[string]any{"model_profiles": map[string]any{"model": map[string]bool{"calibration_unsupported": true}}})
		}
		r.mu.Unlock()
		if ready {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	call := func(model string) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/internal/logosnode/retry_calibration", strings.NewReader(`{"provider_id":7,"model":"`+model+`"}`))
			req.Header.Set("Authorization", "Bearer ops")
			mux.ServeHTTP(w, req)
			done <- w
		}()
		return done
	}
	respond := func(action string, success bool) {
		t.Helper()
		var cmd struct {
			Action string
			ID     string `json:"cmd_id"`
			Params map[string]any
		}
		if e := wsjson.Read(ctx, peer, &cmd); e != nil || cmd.Action != action {
			t.Fatal(cmd, e)
		}
		if action == "sync_model_profiles" {
			ps := cmd.Params["profiles"].(map[string]any)
			if len(ps) != 1 || ps["model"] == nil {
				t.Fatal(ps)
			}
		}
		if e := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": success, "error": "refused"}); e != nil {
			t.Fatal(e)
		}
	}
	if w := <-call("other"); w.Code != 200 || store.cleared.Load() {
		t.Fatal(w.Code, w.Body.String())
	}
	done := call("model")
	respond("sync_model_profiles", false)
	if w := <-done; w.Code != 503 || !strings.Contains(w.Body.String(), `"verdict_cleared":true`) {
		t.Fatal(w.Code, w.Body.String())
	}
	done = call("model")
	respond("sync_model_profiles", true)
	respond("start_calibration_session", true)
	if w := <-done; w.Code != 200 || !strings.Contains(w.Body.String(), `"verdict_cleared":false`) {
		t.Fatal(w.Code, w.Body.String())
	}
}
