package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"
)

type projectServiceConfig struct {
	Image   string
	Volumes []struct {
		Type, Source string
		Bind         struct {
			CreateHostPath *bool `json:"create_host_path"`
		}
	}
}

// A missing required bind would fail during Compose up, after the old
// service has been stopped. Ask Docker on the host while it is still running.
func (e engine) checkBindSources(ctx context.Context, tag string) error {
	raw, err := e.compose(ctx, time.Minute, tag, "config", "--format", "json")
	if err != nil {
		return fmt.Errorf("the bind mounts of tag %s could not be checked: docker compose config failed: %w", tag, err)
	}
	var config struct {
		Services map[string]projectServiceConfig
	}
	if json.Unmarshal([]byte(raw), &config) != nil || config.Services == nil {
		return errors.New("docker compose config did not return a valid services object")
	}
	sources := requiredBinds(config.Services)
	var missing []string
	for _, source := range slices.Sorted(maps.Keys(sources)) {
		bind := sources[source]
		for _, image := range slices.Sorted(maps.Keys(bind.images)) {
			exists, err := bindSourceExists(ctx, source, image)
			if errors.Is(err, errImageUnavailable) {
				continue
			}
			if err != nil {
				return fmt.Errorf("the bind mount %s could not be checked: %w", source, err)
			}
			if !exists {
				for _, svc := range bind.services {
					missing = append(missing, svc+": "+source)
				}
			}
			break
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return fmt.Errorf("tag %s mounts paths that do not exist on this host: %s. Create them and deploy again", tag, strings.Join(missing, ", "))
}

// A source may be shared by active and inactive services. An image that
// was not pulled cannot establish whether Docker will accept the mount.
type requiredBind struct {
	images   map[string]bool
	services []string
}

func requiredBinds(services map[string]projectServiceConfig) map[string]*requiredBind {
	sources := map[string]*requiredBind{}
	for svc, def := range services {
		for _, mount := range def.Volumes {
			create := mount.Bind.CreateHostPath
			if mount.Type != "bind" || create == nil || *create || mount.Source == "" || def.Image == "" {
				continue
			}
			bind := sources[mount.Source]
			if bind == nil {
				bind = &requiredBind{images: map[string]bool{}}
				sources[mount.Source] = bind
			}
			bind.images[def.Image] = true
			bind.services = append(bind.services, svc)
		}
	}
	return sources
}

var errImageUnavailable = errors.New("bind probe image unavailable")

func bindSourceExists(ctx context.Context, source, image string) (bool, error) {
	name := "nm-bind-check-" + rand.Text()
	mount := "type=bind,source=" + source + ",target=/node-manager-bind-check,readonly"
	_, err := docker(ctx, queryTimeout, nil, "create", "--pull", "never", "--network", "none", "--name", name, "--mount", mount, image, "true")
	if err == nil {
		if _, err := docker(context.WithoutCancel(ctx), queryTimeout, nil, "rm", "-f", name); err != nil {
			log.Print(err)
		}
		return true, nil
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "bind source path does not exist"):
		return false, nil
	case strings.Contains(message, "no such image"), strings.Contains(message, "unable to find image"):
		// Inactive services can be listed without an image pulled on this host.
		log.Printf("skipped check of %s: %s is not installed", source, image)
		return false, errImageUnavailable
	default:
		return false, err
	}
}
