package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type serviceError struct {
	message string
	retry   bool
}

func (e *serviceError) Error() string { return e.message }

func maintenanceRetryable(err error) bool {
	var remote *serviceError
	return errors.As(err, &remote) && remote.retry
}

func serviceURL(key, suffix string) string {
	s := strings.TrimRight(setting(key, ""), "/")
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return s + suffix
}

func clipText(text string, limit int) string {
	s := []rune(text)
	return string(s[:min(limit, len(s))])
}

func postService(ctx context.Context, endpoint, call, bearer string, payload map[string]any, timeout time.Duration) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/"+call, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	// Never carry the deployer credentials or worker key to a redirected host.
	client := http.Client{CheckRedirect: func(next *http.Request, prior []*http.Request) error {
		if len(prior) >= 10 || next.URL.Scheme != prior[0].URL.Scheme || next.URL.Host != prior[0].URL.Host {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	res, err := client.Do(req)
	if err != nil {
		return nil, &serviceError{fmt.Sprintf("%s could not be reached: %v", call, err), true}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var details struct {
			Detail  string
			Message string
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 64*1024)).Decode(&details)
		reason := details.Detail
		if reason == "" && bearer != "" {
			reason = details.Message
		}
		if reason != "" {
			// An error body comes from outside this process. Keep a server
			// that echoes request credentials from writing them to its logs.
			for _, secret := range []any{bearer, payload["shared_key"]} {
				if value, ok := secret.(string); ok && value != "" {
					reason = strings.ReplaceAll(reason, value, "[redacted]")
				}
			}
			reason = ": " + clipText(reason, 200)
		}
		retry := res.StatusCode >= 500 || res.StatusCode == 429 || (bearer != "" && res.StatusCode == 408)
		return nil, &serviceError{fmt.Sprintf("%s answered %d%s", call, res.StatusCode, reason), retry}
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, &serviceError{fmt.Sprintf("could not read response to %s: %v", call, err), true}
	}
	var decoded any
	if err = json.Unmarshal(body, &decoded); err != nil {
		return nil, &serviceError{"response to " + call + " is not JSON", true}
	}
	answer, ok := decoded.(map[string]any)
	if !ok {
		return nil, &serviceError{"response to " + call + " is not a JSON object", false}
	}
	return answer, nil
}

func maintenanceEnabled() bool {
	return configuredEngine(false).kind == "worker" && setting("NODE_KEY", "") != "" && serviceURL("ORCHESTRATOR_URL", "") != ""
}

func maintenanceOnce(ctx context.Context, call string, c change, details map[string]any) (map[string]any, error) {
	if !maintenanceEnabled() {
		return nil, &serviceError{"the node maintenance endpoint is not configured", false}
	}
	body := make(map[string]any, len(details)+2)
	for key, val := range details {
		body[key] = val
	}
	body["shared_key"], body["deployment_id"] = setting("NODE_KEY", ""), c.stringValue("id")
	a, err := postService(ctx, serviceURL("ORCHESTRATOR_URL", "/logosdb/providers/logosnode/node-maintenance"), call, "", body, interval("ORCHESTRATOR_TIMEOUT_S", 15*time.Second, false))
	if err == nil && call == "cordon" && a["status"] != "granted" && a["status"] != "denied" {
		return nil, &serviceError{fmt.Sprintf("orchestrator returned unknown cordon status %v", a["status"]), false}
	}
	return a, err
}

func maintenance(ctx context.Context, call string, c change, details map[string]any) (map[string]any, error) {
	limit := time.Now().Add(interval("ORCHESTRATOR_RETRY_WINDOW_S", 2*time.Minute, false))
	for {
		answer, err := maintenanceOnce(ctx, call, c, details)
		if !maintenanceRetryable(err) || !time.Now().Before(limit) {
			return answer, err
		}
		if err = waitContext(ctx, interval("POLL_INTERVAL_S", 5*time.Second, false)); err != nil {
			return nil, err
		}
	}
}
