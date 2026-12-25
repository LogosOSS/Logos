package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"

	"strings"
	"time"
)

// A Docker address is only unique on its worker's own bridge. Model traffic
// and best-effort cancellation must use the same per-worker client tag.
func peerTag(worker, address string) (string, error) {
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte(worker+"\x00"), ip.AsSlice()...))
	return netip.AddrFrom16([16]byte(digest[:16])).String(), nil
}

type orchestratorStatus int

func (s orchestratorStatus) Error() string { return "orchestrator request failed" }
func (a *agentAPI) orchestratorRequest(ctx context.Context, method, path string, body []byte, timeout time.Duration, out any) error {
	secret := os.Getenv("LOGOS_INTERNAL_SECRET")
	if secret == "" {
		return errors.New("orchestrator credential is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint := strings.TrimRight(setting("LOGOS_ORCHESTRATOR_URL", "http://logos-orchestrator:8080"), "/") + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := a.orchestrator.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return orchestratorStatus(response.StatusCode)
	}
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid orchestrator response")
	}
	return nil
}
func (a *agentAPI) readSnapshot(ctx context.Context, target any) error {
	seconds := floatSetting("LOGOS_AGENT_CAPACITY_TIMEOUT_S", 1)
	return a.orchestratorRequest(ctx, "GET", "/logosdb/scheduler_state", nil, time.Duration(seconds*float64(time.Second)), target)
}
func (a *agentAPI) schedulerSnapshot(w http.ResponseWriter, r *http.Request) {
	var snapshot map[string]json.RawMessage
	if err := a.readSnapshot(r.Context(), &snapshot); err != nil || snapshot == nil {
		if errors.Is(err, context.DeadlineExceeded) {
			w.Header().Set("X-Logos-Worker-Error", "capacity-timeout")
		}
		reject(w, 503, "Scheduler snapshot unavailable")
		return
	}
	respond(w, 200, snapshot)
}
func (a *agentAPI) cancelModel(w http.ResponseWriter, r *http.Request, worker string) {
	var body struct {
		Address string `json:"address"`
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&body); err != nil || dec.Decode(new(any)) != io.EOF {
		reject(w, 422, "Invalid model cancellation request")
		return
	}
	tag, err := peerTag(worker, body.Address)
	if err != nil {
		reject(w, 400, "Invalid session address")
		return
	}
	payload, _ := json.Marshal(map[string]string{"tag": "agent:" + tag})
	var result map[string]any
	var value *int64
	if err := a.orchestratorRequest(r.Context(), "POST", "/internal/client_tags/cancel", payload, 5*time.Second, &result); err == nil && result != nil {
		var n int64
		if result["cancelled"] == nil || result["cancelled"] == "" || result["cancelled"] == false {
			value = &n
		} else if i, ok := intArg(result["cancelled"]); ok {
			value = &i
		}
	}
	respond(w, 200, map[string]*int64{"cancelled": value})
}
