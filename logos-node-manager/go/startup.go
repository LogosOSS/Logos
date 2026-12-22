package main

import (
	"log"
	"net/url"
)

func logStartup(e engine) {
	infoLog("Node manager started on %s host for project %s", e.kind, e.project)
	required := []string{e.envFile}
	if e.kind != "agent_worker" && !flagEnabled(envFileValue(e.envFile, "NODE_MANAGER_COMPOSE_FROM_TAG")) {
		required = append(required, e.file)
	}
	for _, path := range required {
		if !fileExists(path) {
			log.Printf("%s does not exist. Deployments need this file.", path)
		}
	}
	if e.kind != "worker" {
		return
	}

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
