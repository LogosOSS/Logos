package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const projectLabel = "com.docker.compose.project"
const serviceLabel = "com.docker.compose.service"
const composeLabel = "com.docker.compose.project.config_files"

func (e engine) containers(ctx context.Context) ([]containerInfo, error) {
	out, err := docker(ctx, queryTimeout, nil, "ps", "-a", "-q", "--no-trunc", "--filter", "label="+projectLabel+"="+e.project)
	if err != nil {
		return nil, fmt.Errorf("docker ps failed: %w", err)
	}
	containers, err := inspectContainers(ctx, strings.Fields(out)...)
	if err != nil {
		return nil, fmt.Errorf("docker inspect failed: %w", err)
	}
	return slices.DeleteFunc(containers, func(c containerInfo) bool { return c.Config.Labels["com.docker.compose.oneoff"] == "True" }), nil
}

func (e engine) replicas(service string) int {
	key := setting("REPLICAS_VARIABLE", "LOGOS_WEBSERVICE_REPLICAS")
	if service != setting("SCALE_SERVICE", "logos-webservice") {
		if service != "logos-gateway" {
			return 1
		}
		key = "LOGOS_GATEWAY_REPLICAS"
	}
	n, _ := strconv.Atoi(envFileValue(e.envFile, key))
	return max(n, 1)
}

func (e engine) startProject(ctx context.Context, c change, tag string) error {
	args := []string{"up", "-d", "--remove-orphans"}
	if e.kind == "core" {
		service := setting("SCALE_SERVICE", "logos-webservice")
		args = append(args, "--scale", service+"="+strconv.Itoa(e.replicas(service)))
	}
	timeout := interval("SWAP_TIMEOUT_S", 5*time.Minute, false)
	until := time.Now().Add(timeout)
	var progress progressLog
	for {
		_, err := e.compose(ctx, timeout, tag, args...)
		if err == nil || e.kind != "agent_worker" || !time.Now().Before(until) {
			return err
		}
		// Compose can leave a partially started project while the relays warm up.
		// Keep the same tag and image pins for every attempt.
		if err := progress.update(c, "retrying docker compose up for the agent worker"); err != nil {
			return err
		}
		if err := waitContext(ctx, interval("POLL_INTERVAL_S", 5*time.Second, false)); err != nil {
			return err
		}
	}
}

func (e engine) expectedAgentImages() map[string]string {
	prefix := e.pins["REGISTRY"] + "/"
	runner := prefix + "logos-agent@sha256:" + e.pins["LOGOS_AGENT_IMAGE_SHA256"]
	relay := e.pins["LOGOS_AGENT_MODEL_RELAY_IMAGE"]
	if relay == "" {
		relay = runner
	}
	return map[string]string{
		"agent-worker":        runner,
		"workspace-image":     prefix + "logos-agent-workspace@sha256:" + e.pins["LOGOS_AGENT_WORKSPACE_IMAGE_SHA256"],
		"logos-agent-gateway": relay, "logos-agent-remote-gateway": relay, "logos-agent-egress-proxy": runner,
	}
}

func previousIDs(c change) []string {
	switch ids := c.Record["previous_container_ids"].(type) {
	case []string:
		return ids
	case []any:
		ss := make([]string, 0, len(ids))
		for _, id := range ids {
			if s, ok := id.(string); ok {
				ss = append(ss, s)
			}
		}
		return ss
	default:
		return nil
	}
}

// An existing container can recover while its dependencies restart. Only
// replacements have to pass their first health check without a restart.
func failedCoreStartup(item containerInfo, before []string) bool {
	if slices.Contains(before, item.ID) {
		return false
	}
	exited := item.State.Status == "exited" || item.State.Status == "dead"
	return (exited && item.State.ExitCode != 0) || item.State.Restarting ||
		item.RestartCount > 0 || item.State.Health.Status == "unhealthy"
}

func (e engine) checkProject(ctx context.Context, c change) (bool, []string, error) {
	servicesRaw, err := e.compose(ctx, time.Minute, "", "config", "--services")
	if err != nil {
		return false, nil, observationError{fmt.Errorf("docker compose config failed: %w", err)}
	}
	services := strings.Fields(servicesRaw)
	items, err := e.containers(ctx)
	if err != nil {
		return false, nil, observationError{err}
	}
	grouped := map[string][]containerInfo{}
	before := previousIDs(c)
	for _, item := range items {
		service := item.Config.Labels[serviceLabel]
		grouped[service] = append(grouped[service], item)
		if e.kind == "core" && failedCoreStartup(item, before) {
			return false, []string{service}, fmt.Errorf("%s failed the container health check (status %s, exit %d, restarts %d)", service, item.State.Status, item.State.ExitCode, item.RestartCount)
		}
	}
	var waiting []string
	if e.kind == "agent_worker" {
		expected := e.expectedAgentImages()
		for svc := range expected {
			if !slices.Contains(services, svc) {
				return false, nil, fmt.Errorf("the compose bundle lacks required service %s", svc)
			}
		}
		for _, svc := range services {
			group := grouped[svc]
			if len(group) != 1 {
				waiting = append(waiting, svc)
				continue
			}
			item := group[0]
			if ref := expected[svc]; ref != "" && item.Config.Image != ref {
				waiting = append(waiting, svc)
				continue
			}
			if svc == "workspace-image" {
				if item.State.Status == "exited" && item.State.ExitCode != 0 {
					return false, []string{svc}, fmt.Errorf("%s exited with code %d", svc, item.State.ExitCode)
				}
				if item.State.Status != "exited" {
					waiting = append(waiting, svc)
				}
			} else if !item.State.Running || item.State.Health.Status != "healthy" {
				waiting = append(waiting, svc)
			}
		}
	} else {
		for _, svc := range services {
			ready := 0
			for _, item := range grouped[svc] {
				if item.State.Running && (item.State.Health.Status == "" || item.State.Health.Status == "healthy") {
					ready++
				}
			}
			if ready < e.replicas(svc) {
				waiting = append(waiting, svc)
			}
		}
		defaultURL := ""
		if setting("DEPLOYER_KEY", "") != "" {
			defaultURL = serviceURL("LOGOS_URL", "/api/info")
		}
		if url := setting("CORE_HEALTH_URL", defaultURL); len(waiting) == 0 && url != "" {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				return false, nil, observationError{err}
			}
			res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			if err != nil {
				return false, nil, nil
			}
			res.Body.Close()
			if res.StatusCode < 200 || res.StatusCode >= 300 {
				return false, nil, nil
			}
		}
	}
	return len(waiting) == 0, waiting, nil
}

func (e engine) verifyProject(ctx context.Context, c change) error {
	timeout := interval("CORE_VERIFY_TIMEOUT_S", 15*time.Minute, false)
	until := time.Now().Add(timeout)
	var since time.Time
	var progress progressLog
	for {
		ready, services, err := e.checkProject(ctx, c)
		if !ready && !time.Now().Before(until) && err == nil {
			err = fmt.Errorf("not ready after %s: %s", timeout, strings.Join(services, ", "))
		}
		if err != nil {
			if len(services) > 0 && c.stringValue("failure_logs") == "" {
				args := append([]string{"logs", "--no-color", "--tail", "30"}, services...)
				output, _ := e.compose(ctx, queryTimeout, "", args...)
				c.Record["failure_logs"] = failureLogTail(output)
			}
			return err
		}
		if ready {
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) >= interval("STABILITY_WINDOW_S", time.Minute, true) {
				return nil
			}
		} else {
			since = time.Time{}
			note := "waiting for the core health endpoint"
			if len(services) > 0 {
				note = "waiting for services: " + strings.Join(services, ", ")
			}
			if err := progress.update(c, note); err != nil {
				return err
			}
		}
		if err := waitContext(ctx, interval("POLL_INTERVAL_S", 5*time.Second, false)); err != nil {
			return err
		}
	}
}
