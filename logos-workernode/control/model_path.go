package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"logos.local/worker/lane"
)

var placeholderTarget = regexp.MustCompile(`\{model_path\}([^\s,;="'\}]*)(?:[\s,;="'\}]|$)`)

func snapshotArgTargets(args []string, snapshot string) (missing []string) {
	for i, arg := range args {
		isAdapter := strings.HasPrefix(arg, "--lora-modules=") || i > 0 && args[i-1] == "--lora-modules"
		for _, m := range placeholderTarget.FindAllStringSubmatch(arg, -1) {
			rel := strings.TrimPrefix(m[1], "/")
			if rel == "" {
				continue
			}
			if !filepath.IsLocal(rel) {
				missing = append(missing, rel)
				continue
			}
			p := filepath.Join(snapshot, rel)
			st, err := os.Stat(p)
			if err != nil {
				missing = append(missing, rel)
				continue
			}
			_, conf := os.Stat(filepath.Join(p, "adapter_config.json"))
			if isAdapter || conf == nil {
				_, safe := os.Stat(filepath.Join(p, "adapter_model.safetensors"))
				_, bin := os.Stat(filepath.Join(p, "adapter_model.bin"))
				if !st.IsDir() || conf != nil || safe != nil && bin != nil {
					missing = append(missing, rel)
				}
			}
		}
	}
	return missing
}

func expandModelPath(ctx context.Context, c lane.Config, command *lane.Launch) error {
	source := parseModelSource(command.Args)
	placeholders := slices.ContainsFunc(command.Args, func(s string) bool { return strings.Contains(s, "{model_path}") })
	if source.subfolder != "" || source.invalidSubfolder {
		if err := source.validate(); err != nil {
			return err
		}
		command.Args = withoutSubfolder(command.Args)
		// A converted checkpoint already has a local path and served name.
		converted := command.Args[2] != c.Model
		if converted && !placeholders {
			return nil
		}
		folder, err := ensureSubfolder(ctx, c.Model, source, command.Env)
		if err != nil {
			return err
		}
		if !converted {
			command.Args[2] = folder
			command.Args = slices.Insert(command.Args, 3, "--served-model-name", c.Model)
		}
		return substituteModelPath(command, folder)
	}
	if !placeholders {
		return nil
	}
	snap := ""
	if st, err := os.Stat(c.Model); err == nil && st.IsDir() {
		snap, _ = filepath.Abs(c.Model)
	} else {
		if _, err := modelHubPath(c.Model); err != nil {
			return err
		}
		rev := cmp.Or(source.revision, "main")
		if !validRevision(rev) {
			return errors.New("invalid snapshot revision")
		}
		hub := cmp.Or(command.Env["HF_HUB_CACHE"], filepath.Join(command.Env["HF_HOME"], "hub"))
		snap = cachedRevision(hub, c.Model, rev)
		if snap == "" || len(snapshotArgTargets(command.Args, snap)) > 0 {
			if hubOffline(command.Env["HF_HUB_OFFLINE"]) {
				return errors.New("required files are absent while the model hub is offline")
			}
			endpoint := cmp.Or(command.Env["HF_ENDPOINT"], "https://huggingface.co")
			token := command.Env["HF_TOKEN"]
			inv, err := hubRevision(ctx, endpoint, c.Model, rev, token)
			if err != nil {
				return err
			}
			snap = filepath.Join(cacheModelDir(hub, c.Model), "snapshots", inv.hash)
			// Existing partial snapshots need only the adapter files referenced by this launch.
			if missing := snapshotArgTargets(command.Args, snap); len(missing) > 0 {
				var selected []modelFile
				var n int64
				for _, f := range inv.files {
					if slices.ContainsFunc(missing, func(path string) bool { return f.name == path || strings.HasPrefix(f.name, path+"/") }) {
						selected = append(selected, f)
						n += f.bytes
					}
				}
				if len(selected) > 0 {
					inv.files, inv.size = selected, n
				}
			}
			if err = downloadSnapshot(ctx, endpoint, hub, c.Model, rev, token, inv); err != nil {
				return err
			}
		}
	}
	return substituteModelPath(command, snap)
}

func substituteModelPath(command *lane.Launch, snap string) error {
	if missing := snapshotArgTargets(command.Args, snap); len(missing) > 0 {
		return fmt.Errorf("required model snapshot paths are incomplete: %s", strings.Join(missing, ", "))
	}
	for i, arg := range command.Args {
		command.Args[i] = strings.ReplaceAll(arg, "{model_path}", snap)
	}
	return nil
}
