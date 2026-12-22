package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
		return err
	}
	var config struct {
		Services map[string]projectServiceConfig
	}
	if json.Unmarshal([]byte(raw), &config) != nil || config.Services == nil {
		return errors.New("docker compose config did not return a valid services object")
	}
	checked := map[string]bool{}
	var missing []string
	for service, def := range config.Services {
		for _, mount := range def.Volumes {
			create := mount.Bind.CreateHostPath
			if mount.Type != "bind" || create == nil || *create || mount.Source == "" || def.Image == "" {
				continue
			}
			if _, ok := checked[mount.Source]; !ok {
				exists, err := bindSourceExists(ctx, mount.Source, def.Image)
				if err != nil {
					return fmt.Errorf("cannot check bind source %s: %w", mount.Source, err)
				}
				checked[mount.Source] = exists
			}
			if !checked[mount.Source] {
				missing = append(missing, service+": "+mount.Source)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return fmt.Errorf("required bind sources are missing on the host: %s", strings.Join(missing, ", "))
}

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
		return true, nil
	default:
		return false, err
	}
}
