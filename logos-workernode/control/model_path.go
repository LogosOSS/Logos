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
	"strconv"
	"strings"

	"logos.local/worker/device"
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
	if !slices.ContainsFunc(command.Args, func(s string) bool { return strings.Contains(s, "{model_path}") }) {
		return nil
	}
	snap := ""
	if st, err := os.Stat(c.Model); err == nil && st.IsDir() {
		snap, _ = filepath.Abs(c.Model)
	} else {
		if _, err := modelHubPath(c.Model); err != nil {
			return err
		}
		rev := "main"
		for i, arg := range command.Args {
			if after, ok := strings.CutPrefix(arg, "--revision="); ok {
				rev = after
			} else if arg == "--revision" && i+1 < len(command.Args) {
				rev = command.Args[i+1]
			}
		}
		if !filepath.IsLocal(rev) || filepath.Clean(rev) != rev || rev == "." {
			return errors.New("invalid snapshot revision")
		}
		hub := cmp.Or(command.Env["HF_HUB_CACHE"], filepath.Join(command.Env["HF_HOME"], "hub"))
		dir := cacheModelDir(hub, c.Model)
		hash := rev
		if !objectHash.MatchString(hash) {
			b, _ := os.ReadFile(filepath.Join(dir, "refs", rev))
			hash = strings.TrimSpace(string(b))
		}
		if objectHash.MatchString(hash) {
			snap = filepath.Join(dir, "snapshots", hash)
			if st, err := os.Stat(snap); err != nil || !st.IsDir() {
				snap = ""
			}
		}
		if snap == "" || len(snapshotArgTargets(command.Args, snap)) > 0 {
			if offline, _ := strconv.ParseBool(command.Env["HF_HUB_OFFLINE"]); offline {
				return errors.New("required files are absent while the model hub is offline")
			}
			endpoint := cmp.Or(command.Env["HF_ENDPOINT"], "https://huggingface.co")
			token := command.Env["HF_TOKEN"]
			inv, err := hubRevision(ctx, endpoint, c.Model, rev, token)
			if err != nil {
				return err
			}
			snap = filepath.Join(dir, "snapshots", inv.hash)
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
			usage := device.Disk(hub)
			if float64(inv.size)/mib > number(usage["free_mb"])-max(1024, number(usage["total_mb"])*.05) {
				return errors.New("model snapshot exceeds the disk budget")
			}
			if err = persistRevision(ctx, endpoint, hub, c.Model, rev, token, inv); err != nil {
				return err
			}
		}
		if missing := snapshotArgTargets(command.Args, snap); len(missing) > 0 {
			return fmt.Errorf("required model snapshot paths are incomplete: %s", strings.Join(missing, ", "))
		}
	}
	for i, arg := range command.Args {
		command.Args[i] = strings.ReplaceAll(arg, "{model_path}", snap)
	}
	return nil
}
