package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// notSharedKeys are the settings that a node never takes from another node. The node finds the tensor parallel
// size, the KV cache and the context length in its own calibration. The pipeline size and the GPU choice
// belong to the hardware of the source node.
var notSharedKeys = []string{"tensor_parallel_size", "kv_cache_memory_bytes", "max_model_len", "pipeline_parallel_size", "gpu_devices"}

func flagName(arg string) string {
	name, _, _ := strings.Cut(arg, "=")
	return strings.ReplaceAll(name, "_", "-")
}

// placementFlags are the command-line forms of the placement settings that a node never takes. The launcher appends the extra
// arguments after the options it builds from the stored placement, so a copied flag would override the value of the node.
var placementFlags = []string{
	"--tensor-parallel-size", "-tp", "--pipeline-parallel-size", "-pp", "--data-parallel-size", "-dp",
	"--max-model-len", "--kv-cache-memory-bytes", "--kv-cache-memory",
}

// splitArgs separates the arguments that pick accepts from the others. An accepted option that has its value as a separate
// argument takes that value with it. The trust flag has no value.
func splitArgs(args []any, pick func(name string) bool) (rest, picked []any) {
	for i := 0; i < len(args); i++ {
		text := fmt.Sprint(args[i])
		name := flagName(text)
		if !pick(name) {
			rest = append(rest, args[i])
			continue
		}
		picked = append(picked, args[i])
		if name != trustFlag && !strings.Contains(text, "=") && i+1 < len(args) && !strings.HasPrefix(fmt.Sprint(args[i+1]), "-") {
			i++
			picked = append(picked, args[i])
		}
	}
	return rest, picked
}

// ownArgFlags says which options of the extra arguments stay with a node. These are the placement options and the approval of
// remote code. Each source of arguments stands on its own: if the node trusts remote code there, then its pinned revision
// stays with that approval, because a changed pin would withdraw the approval on every node.
func ownArgFlags(own []any) func(string) bool {
	trusted := slices.ContainsFunc(own, func(arg any) bool { return flagName(fmt.Sprint(arg)) == trustFlag })
	return func(name string) bool {
		return name == trustFlag || name == codeRevisionFlag || trusted && name == revisionFlag || slices.Contains(placementFlags, name)
	}
}

// sharedSettings are the settings of a source entry that another node takes. own are the settings of the node for the same
// kind of source, nil if it has none: its extra arguments for placement and remote code stay as they are.
func sharedSettings(values, own map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range values {
		if slices.Contains(notSharedKeys, key) {
			continue
		}
		out[key] = value
	}
	ownList, _ := own["extra_args"].([]any)
	pick := ownArgFlags(ownList)
	if list, ok := out["extra_args"].([]any); ok {
		out["extra_args"], _ = splitArgs(list, pick)
	}
	if _, mine := splitArgs(ownList, pick); len(mine) > 0 {
		kept, _ := out["extra_args"].([]any)
		out["extra_args"] = append(slices.Clone(kept), mine...)
	}
	if list, ok := out["extra_args"].([]any); ok && len(list) == 0 {
		delete(out, "extra_args")
	}
	return out
}

// ownPlacement are the settings that a node keeps when it takes a shared configuration.
func ownPlacement(values map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range notSharedKeys {
		if value, ok := values[key]; ok {
			out[key] = value
		}
	}
	return out
}

// sharedEntry is the entry that a node stores when it takes the configuration of a source entry.
// own is the entry of the node for the model, nil if it has none.
func sharedEntry(model string, source ConfigEntry, own *ConfigEntry) ConfigEntry {
	var ownCapability, ownOverrides map[string]any
	if own != nil {
		ownCapability, ownOverrides = own.Capability, own.Overrides
	}
	entry := ConfigEntry{Model: model, Capability: sharedSettings(source.Capability, ownCapability), Overrides: sharedSettings(source.Overrides, ownOverrides)}
	if own != nil {
		for key, value := range ownPlacement(own.Capability) {
			entry.Capability[key] = value
		}
		for key, value := range ownPlacement(own.Overrides) {
			entry.Overrides[key] = value
		}
	}
	return entry
}

// errOwnSettings says that the node has settings of its own for the model, which the automatic sharing leaves alone.
var errOwnSettings = errors.New("the node has its own settings for the model")

// shareRefused is a refusal of the configuration by the target node: the settings do not fit that node. Another try with the same
// settings gives the same answer, unlike a lost connection or a change that raced.
type shareRefused struct{ reason string }

func (e shareRefused) Error() string { return e.reason }

func configEntries(cfg NodeConfig) ([]ConfigEntry, error) {
	var entries []ConfigEntry
	if len(cfg.Entries) == 0 {
		return entries, nil
	}
	return entries, json.Unmarshal(cfg.Entries, &entries)
}

// applyShare stores the configuration of a model on a target node, from the stored entry of the source node.
// The worker of the target validates it, so the worker must be connected. The node calibrates the model itself later.
func (o Operations) applyShare(ctx context.Context, source int64, model string, target int64, user *int64, keepOwn bool) error {
	sourceCfg, err := o.Store.Config(ctx, source)
	if err != nil {
		return fmt.Errorf("read the configuration of the source node: %w", err)
	}
	sourceEntries, err := configEntries(sourceCfg)
	if err != nil {
		return fmt.Errorf("read the configuration of the source node: %w", err)
	}
	i := slices.IndexFunc(sourceEntries, func(e ConfigEntry) bool { return e.Model == model })
	if i < 0 {
		return errors.New("the source node has no configuration for this model")
	}
	s, ok := o.opSession(target)
	if !ok || !o.supports(s, "validate_node_config") || !o.supports(s, "sync_node_config") {
		return ErrOffline
	}
	cfg, err := o.Store.Config(ctx, target)
	if err != nil {
		return fmt.Errorf("read the configuration of the target node: %w", err)
	}
	entries, err := configEntries(cfg)
	if err != nil {
		return fmt.Errorf("read the configuration of the target node: %w", err)
	}
	var own *ConfigEntry
	next := slices.Clone(entries)
	at := slices.IndexFunc(next, func(e ConfigEntry) bool { return e.Model == model })
	if at >= 0 {
		own = &next[at]
	}
	// The automatic sharing never replaces settings that the node has. This is decided on the configuration whose revision
	// the save expects, so a save of an admin that came meanwhile makes the save below fail instead of being overwritten.
	if keepOwn && own != nil && (len(own.Capability) > 0 || len(own.Overrides) > 0) {
		return errOwnSettings
	}
	taken := sharedEntry(model, sourceEntries[i], own)
	if at >= 0 {
		next[at] = taken
	} else {
		next = append(next, taken)
	}
	plan, problems, err := o.Store.PrepareConfig(ctx, target, cfg, next)
	if err != nil {
		return fmt.Errorf("prepare the configuration of the target node: %w", err)
	}
	if len(problems) > 0 {
		return shareRefused{strings.Join(problems, "; ")}
	}
	reply, err := o.workerCommand(ctx, s, "validate_node_config", map[string]any{"entries": plan.validationEntries(plan.Entries)}, 30*time.Second)
	if err != nil {
		return fmt.Errorf("the worker could not validate the configuration: %w", err)
	}
	if !reply.Success {
		problems := reply.Errors
		if len(problems) == 0 {
			problems = strings.Split(reply.Error, "; ")
		}
		return shareRefused{strings.Join(problems, "; ")}
	}
	revision, saved, effects, err := o.Store.SaveConfig(ctx, target, cfg.Revision, user, plan)
	if err != nil {
		return fmt.Errorf("store the configuration of the target node: %w", err)
	}
	if !saved {
		return fmt.Errorf("the configuration of the target node changed meanwhile (revision %d)", revision)
	}
	_, _ = o.workerCommand(ctx, s, "sync_node_config", map[string]any{"revision": revision, "yaml_imported": true, "entries": plan.Entries}, 20*time.Second)
	o.applyConfigEffects(ctx, effects)
	if err := o.Store.setShare(ctx, source, model, target, "shared", user); err != nil {
		return err
	}
	o.Registry.clearShareFailure(shareKey{source, model, target})
	return nil
}
