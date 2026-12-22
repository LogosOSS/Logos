package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

func (e engine) bundleName() string {
	if e.kind == "worker" {
		return "worker.yml"
	}
	if e.self {
		if e.kind == "core" {
			return "deployer.yml"
		}
		return "agent-worker-deployer.yml"
	}
	if e.kind == "core" {
		return "core.yaml"
	}
	return "agent-worker.yaml"
}

func (e engine) registry() string {
	if r := envFileValue(e.envFile, "REGISTRY"); r != "" {
		return r
	}
	return "ghcr.io/logososs"
}

func (e engine) fetchBundle(ctx context.Context, id, tag string) (string, string, error) {
	if e.kind != "agent_worker" && !flagEnabled(envFileValue(e.envFile, "NODE_MANAGER_COMPOSE_FROM_TAG")) {
		return "", "", nil
	}
	image := e.registry() + "/logos-node-manager:" + tag
	_, err := docker(ctx, pullTimeout(), nil, "pull", image)
	if err != nil {
		missing := regexp.MustCompile(`manifest unknown|manifest for \S+ not found|failed to resolve reference [^\n]*: not found`)
		if e.kind != "agent_worker" && missing.MatchString(strings.ToLower(err.Error())) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("the image %s could not be downloaded: %w", image, err)
	}
	raw, err := docker(ctx, queryTimeout, nil, "image", "inspect", "--format", "{{json .Config.Labels}}", image)
	if err != nil {
		return "", "", err
	}
	var labels map[string]string
	if err = json.Unmarshal([]byte(raw), &labels); err != nil {
		return "", "", err
	}
	version := labels["io.logos.compose-bundle"]
	if version == "" {
		if e.kind == "agent_worker" {
			return "", "", fmt.Errorf("%s does not carry the dedicated agent-worker compose bundle", image)
		}
		return "", "", nil
	}
	if version != "1" {
		return "", "", fmt.Errorf("the image %s carries Compose files of layout %s. Update the node manager of this host to read this layout", image, version)
	}
	if e.self {
		id = "self-" + id
	}
	dir := filepath.Join(stateDirectory(), "compose", id)
	if err = os.MkdirAll(dir, 0755); err != nil {
		return "", "", err
	}
	name := e.bundleName()
	f, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return "", "", err
	}
	tmp := f.Name()
	f.Close()
	defer os.Remove(tmp)
	container := "nm-compose-" + id
	docker(ctx, queryTimeout, nil, "rm", "-f", container)
	if _, err = docker(ctx, queryTimeout, nil, "create", "--pull", "never", "--name", container, image); err != nil {
		return "", "", err
	}
	defer docker(context.WithoutCancel(ctx), queryTimeout, nil, "rm", "-f", container)
	if _, err = docker(ctx, queryTimeout, nil, "cp", container+":/compose/"+name, tmp); err != nil {
		if e.self && e.kind != "agent_worker" && missingBundleFile(err) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("/compose/%s could not be copied out of %s: %w", name, image, err)
	}
	info, err := os.Lstat(tmp)
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() {
		return "", "", errors.New("Compose bundle must be a regular file")
	}
	if info.Size() < 1 || info.Size() > 1<<20 {
		return "", "", fmt.Errorf("/compose/%s in %s is empty or too large (%d bytes, maximum 1 MiB)", name, image, info.Size())
	}
	data, err := os.ReadFile(tmp)
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, name)
	if err = os.Rename(tmp, path); err != nil {
		return "", "", err
	}
	return path, fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// A missing CLI can also return "no such file or directory". Only trust the
// copy command's own output when deciding whether to use the host file.
func missingBundleFile(err error) bool {
	failed, ok := errors.AsType[*dockerFailure](err)
	if !ok {
		return false
	}
	message := strings.ToLower(failed.output)
	return strings.Contains(message, "could not find the file") || strings.Contains(message, "no such file or directory")
}

var pullDigest = regexp.MustCompile(`(?m)^Digest: sha256:([a-f0-9]{64})$`)
var hexDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

func releaseDigest(ctx context.Context, repo, tag string) (string, error) {
	ref := repo + ":" + tag
	out, err := docker(ctx, pullTimeout(), nil, "pull", ref)
	if err != nil {
		return "", fmt.Errorf("could not pull %s: %w", ref, err)
	}
	if m := pullDigest.FindStringSubmatch(out); m != nil {
		return m[1], nil
	}
	out, err = docker(ctx, queryTimeout, nil, "image", "inspect", "--format", "{{json .RepoDigests}}", ref)
	if err != nil {
		return "", err
	}
	var refs []string
	if err = json.Unmarshal([]byte(out), &refs); err != nil {
		return "", err
	}
	var found []string
	for _, s := range refs {
		if digest, ok := strings.CutPrefix(s, repo+"@sha256:"); ok && !slices.Contains(found, digest) {
			found = append(found, digest)
		}
	}
	if len(found) == 1 && hexDigest.MatchString(found[0]) {
		return found[0], nil
	}
	return "", fmt.Errorf("could not determine the manifest digest of %s", ref)
}

func (e *engine) loadPins(c change) {
	e.pins = map[string]string{}
	switch values := c.Record["agent_image_env"].(type) {
	case map[string]string:
		for k, v := range values {
			e.pins[k] = v
		}
	case map[string]any:
		for k, v := range values {
			if s, ok := v.(string); ok {
				e.pins[k] = s
			}
		}
	}
}

func checkRecordedBundle(path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("the compose file of this deployment is missing: %s", path)
	}
	return nil
}

var errManagerComposeMissing = errors.New("the compose file of the manager does not exist")

func (e *engine) prepare(ctx context.Context, c change) error {
	e.activeFile = c.stringValue("compose_file")
	e.loadPins(c)
	phase := c.stringValue("phase")
	// Recovery needs only the previous release, even if the rejected
	// bundle has already disappeared when the manager restarts.
	if !e.self && e.kind == "core" && phase == "rolling_back" {
		return nil
	}
	if !e.self && (c.Record["compose_settled"] == true || (phase != "queued" && phase != "pulling")) {
		return checkRecordedBundle(e.activeFile)
	}
	id, tag := c.stringValue("id"), c.stringValue("tag")
	path, hash, err := e.fetchBundle(ctx, id, tag)
	if err != nil {
		return err
	}
	e.activeFile = path
	if path == "" && (e.kind == "agent_worker" || flagEnabled(envFileValue(e.envFile, "NODE_MANAGER_COMPOSE_FROM_TAG"))) {
		c.event("the image of the tag carries no compose file: using the compose file of the host")
	}
	if path != "" && e.kind == "agent_worker" && !e.self {
		registry := e.pins["REGISTRY"]
		if registry == "" {
			registry = e.registry()
			e.pins["REGISTRY"] = registry
		}
		for _, p := range []struct{ key, repo string }{{"LOGOS_AGENT_IMAGE_SHA256", "logos-agent"}, {"LOGOS_AGENT_WORKSPACE_IMAGE_SHA256", "logos-agent-workspace"}} {
			if e.pins[p.key] != "" {
				continue
			}
			e.pins[p.key], err = releaseDigest(ctx, registry+"/"+p.repo, tag)
			if err != nil {
				return err
			}
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), "${LOGOS_AGENT_MODEL_RELAY_IMAGE:") && e.pins["LOGOS_AGENT_MODEL_RELAY_IMAGE"] == "" {
			repo := registry + "/logos-agent-model-relay"
			digest, err := releaseDigest(ctx, repo, tag)
			if err != nil {
				return err
			}
			e.pins["LOGOS_AGENT_MODEL_RELAY_IMAGE"] = repo + "@sha256:" + digest
		}
		c.Record["agent_image_env"] = e.pins
		if err := c.save(); err != nil {
			return err
		}
	}
	if path != "" {
		if _, err = e.compose(ctx, time.Minute, tag, "config", "-q"); err != nil {
			e.activeFile = ""
			return fmt.Errorf("the compose file of tag %s does not work with the .env file of this host: %w", tag, err)
		}
		c.event("using the compose file " + filepath.Base(path) + " of tag " + tag + " (sha256 " + hash[:12] + ")")
	} else if e.self {
		info, err := os.Stat(e.file)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", errManagerComposeMissing, e.file)
		}
	}
	c.Record["compose_file"], c.Record["compose_sha256"] = path, hash
	if !e.self {
		c.Record["compose_settled"] = true
		if e.kind == "worker" {
			old := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
			if f, err := os.Stat(old); err == nil && f.Mode().IsRegular() {
				c.Record["previous_compose_file"] = old
			}
		}
	}
	return c.save()
}
