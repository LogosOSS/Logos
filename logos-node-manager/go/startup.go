package main

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// logStartup reports configuration problems and returns whether Docker can be queried.
func logStartup(e engine) bool {
	infoLog("Node manager started on %s host for project %s", e.kind, e.project)
	logSelfUpdateMode(e)
	required := []string{e.envFile}
	if e.kind != "agent_worker" && !flagEnabled(envFileValue(e.envFile, "NODE_MANAGER_COMPOSE_FROM_TAG")) {
		required = append(required, e.file)
	}
	ready := true
	for _, path := range required {
		if !fileExists(path) {
			ready = false
			log.Printf("%s does not exist. Deployments need this file.", path)
		}
	}
	logDockerLogin()
	if e.kind == "worker" {
		logWorkerStartup()
	}
	return ready
}

func logWorkerStartup() {
	// Only expose the origin, never user information, query parameters or keys.
	origin := ""
	if address := serviceURL("ORCHESTRATOR_URL", ""); address != "" && setting("NODE_KEY", "") != "" {
		endpoint, _ := url.Parse(address) // serviceURL already validated the address.
		origin = endpoint.Scheme + "://" + endpoint.Host
		infoLog("The end of a deployment is reported to %s", origin)
	} else {
		infoLog("NODE_MANAGER_ORCHESTRATOR_URL or NODE_MANAGER_NODE_KEY is missing or invalid: the end of a deployment is not reported")
	}
	switch {
	case !flagEnabled(setting("DRAIN_ENABLED", "false")):
		infoLog("Draining is switched off")
	case origin != "":
		infoLog("Draining is enabled: the node is cordoned at %s before the container is replaced", origin)
	default:
		log.Print("Draining is enabled, but NODE_MANAGER_ORCHESTRATOR_URL or NODE_MANAGER_NODE_KEY is missing or invalid")
	}
}

// Report counts and the need for an external credential helper without
// exposing registry names, credentials, helper names or raw parser errors.
func logDockerLogin() {
	directory := os.Getenv("DOCKER_CONFIG")
	if directory == "" {
		directory = "/root/.docker"
	}
	raw, err := os.ReadFile(filepath.Join(directory, "config.json"))
	if os.IsNotExist(err) {
		infoLog("no Docker login file")
		return
	}
	var config *struct {
		Auths       map[string]json.RawMessage
		CredsStore  string
		CredHelpers map[string]string
	}
	if err != nil || json.Unmarshal(raw, &config) != nil || config == nil {
		infoLog("Docker login file is unreadable")
		return
	}
	note := ""
	if config.CredsStore != "" || len(config.CredHelpers) > 0 {
		note = " (a credential helper is configured)"
	}
	infoLog("Docker login file: %d registry login(s)%s", len(config.Auths), note)
}

// Query each version independently. A missing daemon need not prevent
// the Compose client from reporting its version. Keep command errors private.
func dockerVersions(ctx context.Context) string {
	engine, err := docker(ctx, 5*time.Second, nil, "version", "--format", "{{.Server.Version}} (API {{.Server.APIVersion}})")
	if err != nil || engine == "" {
		engine = "unavailable"
	}
	compose, err := docker(ctx, 5*time.Second, nil, "compose", "version", "--short")
	if err != nil || compose == "" {
		compose = "unavailable"
	}
	return "engine " + engine + ", compose " + compose
}
