package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"logos.local/worker/device"
)

const mib = 1024 * 1024

type cacheEntry struct {
	size     int64
	revision string
}
type cacheCandidate struct {
	name             string
	size             int64
	sleep            bool
	replicas, asleep int
	resident         float64
}
type workerRAMCache struct {
	home, source string
	entries      map[string]cacheEntry
	since        map[string]time.Time
	first        bool
}

func planRAM(candidates []cacheCandidate, available, total, held float64) ([]cacheCandidate, float64) {
	entries := slices.Clone(candidates)
	slices.SortStableFunc(entries, func(a, b cacheCandidate) int {
		if a.sleep != b.sleep {
			if a.sleep {
				return 1
			}
			return -1
		}
		if n := cmp.Compare(a.size, b.size); n != 0 {
			return n
		}
		return cmp.Compare(a.name, b.name)
	})
	floor := max(8192, min(32768, .05*total))
	for _, c := range entries {
		if c.sleep {
			floor += float64(max(0, c.replicas-c.asleep)) * c.resident
		}
	}
	budget := max(0, available+held-floor)
	out := make([]cacheCandidate, 0, len(entries))
	for _, c := range entries {
		size := float64(c.size) / mib
		if !c.sleep {
			out = append(out, c)
		} else if size <= budget {
			budget -= size
			out = append(out, c)
		}
	}
	return out, floor
}

func cacheInventory(root string) (cacheEntry, bool) {
	ref, err := os.ReadFile(filepath.Join(root, "refs", "main"))
	rev := strings.TrimSpace(string(ref))
	if err != nil || !objectHash.MatchString(rev) {
		return cacheEntry{}, false
	}
	bulk := false
	entry := cacheEntry{revision: rev}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if st.Mode().IsRegular() {
			entry.size += st.Size()
		}
		if strings.HasPrefix(p, filepath.Join(root, "snapshots", rev)+string(filepath.Separator)) {
			target, err := os.Stat(p)
			if err != nil {
				return err
			}
			if target.Mode().IsRegular() && target.Size() >= 10*mib {
				bulk = true
			}
		}
		return nil
	})
	return entry, err == nil && bulk
}

func (e *laneEngine) initRAMCache() {
	root := os.Getenv("LOGOS_TMPFS_CACHE_PATH")
	if root == "" {
		return
	}
	source := filepath.Join(cmp.Or(os.Getenv("HF_HOME"), filepath.Join(cmp.Or(os.Getenv("LOGOS_WORKER_CACHE_ROOT"), e.cfg.Worker.Cache, e.cfg.Worker.Models), ".hf_cache")), "hub")
	// Never reclaim from a cache directory that aliases the disk source.
	ram, err := filepath.EvalSymlinks(root)
	if err != nil {
		return
	}
	src, err := filepath.EvalSymlinks(source)
	if err != nil {
		return
	}
	dst := filepath.Join(ram, "hub")
	if err = os.MkdirAll(dst, 0755); err != nil {
		return
	}
	dst, err = filepath.EvalSymlinks(dst)
	if err != nil {
		return
	}
	if src == dst || strings.HasPrefix(src, dst+string(filepath.Separator)) || strings.HasPrefix(dst, src+string(filepath.Separator)) {
		return
	}
	e.ram = &workerRAMCache{home: ram, source: src, entries: map[string]cacheEntry{}, since: map[string]time.Time{}, first: true}
	dirs, _ := os.ReadDir(dst)
	for _, d := range dirs {
		if !d.IsDir() || !strings.HasPrefix(d.Name(), "models--") {
			continue
		}
		name := strings.ReplaceAll(strings.TrimPrefix(d.Name(), "models--"), "--", "/")
		if _, err = modelHubPath(name); err != nil {
			continue
		}
		if entry, ok := cacheInventory(filepath.Join(dst, d.Name())); ok {
			e.ram.entries[name] = entry
		}
	}
}

func copyRAMSnapshot(ctx context.Context, src, dst string, room func() bool) error {
	tree, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer tree.Close()
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			within := filepath.Clean(filepath.Join(filepath.Dir(rel), link))
			if filepath.IsAbs(link) || !filepath.IsLocal(within) {
				return errors.New("model snapshot symlink leaves cache directory")
			}
			if _, err = tree.Stat(rel); err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected model cache entry")
		}
		if !room() {
			return errors.New("host memory or tmpfs has reached its reserve")
		}
		in, err := tree.Open(rel)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			return err
		}
		defer out.Close()
		for {
			if err = ctx.Err(); err != nil {
				return err
			}
			_, err = io.CopyN(out, in, 32*mib)
			if errors.Is(err, io.EOF) {
				return out.Close()
			}
			if err != nil {
				return err
			}
			if !room() {
				return errors.New("host memory or tmpfs has reached its reserve")
			}
		}
	})
}

func (e *laneEngine) ramCandidatesLocked() map[string]cacheCandidate {
	out := map[string]cacheCandidate{}
	for _, name := range e.cfg.Logos.Configured {
		p := e.profiles[name]
		if number(p["base_residency_mb"]) <= 0 {
			continue
		}
		sleep := !e.cfg.Engines.VLLM.DisableSleep
		if b, ok := e.cfg.Engines.VLLM.Overrides[name]["enable_sleep_mode"].(bool); ok {
			sleep = sleep && b
		} else if b, ok := e.cfg.Logos.Overrides[name]["enable_sleep_mode"].(bool); ok {
			sleep = sleep && b
		}
		out[name] = cacheCandidate{name: name, sleep: sleep, resident: cmp.Or(number(p["host_ram_residual_mb"]), number(p["host_ram_mb"]), number(p["disk_size_bytes"])/mib)}
	}
	for _, l := range e.lanes {
		c := out[l.config.Model]
		c.name = l.config.Model
		if l.config.Engine.Sleep {
			c.sleep = true
			c.replicas++
			if l.sleeping == "sleeping" {
				c.asleep++
			}
		}
		out[c.name] = c
	}
	return out
}

func (e *laneEngine) usesRAMLocked(name string) bool {
	if e.calibratingModel == name {
		return true
	}
	for _, l := range e.lanes {
		if l.config.Model == name && l.ramHome != "" && l.exitCode == nil {
			return true
		}
	}
	return false
}

func (e *laneEngine) replanRAM(ctx context.Context, memory func() map[string]any, diskSpace func(string) map[string]any) {
	e.mu.Lock()
	r := e.ram
	if r == nil {
		e.mu.Unlock()
		return
	}
	candidates := e.ramCandidatesLocked()
	e.mu.Unlock()
	var cs []cacheCandidate
	source := map[string]cacheEntry{}
	for name, c := range candidates {
		if _, err := modelHubPath(name); err != nil {
			continue
		}
		entry, ok := cacheInventory(cacheModelDir(r.source, name))
		if !ok {
			continue
		}
		c.size = entry.size
		c.replicas = max(1, c.replicas)
		if c.resident <= 0 {
			c.resident = float64(entry.size) / mib
		}
		cs = append(cs, c)
		source[name] = entry
	}
	e.mu.Lock()
	var held float64
	for _, v := range r.entries {
		held += float64(v.size) / mib
	}
	e.mu.Unlock()
	mem := memory()
	available, total := number(mem["available_mb"]), number(mem["total_mb"])
	if total <= 0 {
		return
	}
	order, floor := planRAM(cs, available, total, held)
	keep := map[string]bool{}
	for _, c := range order {
		keep[c.name] = true
	}
	e.mu.Lock()
	for name := range r.since {
		if !keep[name] {
			delete(r.since, name)
		}
	}
	for name, entry := range r.entries {
		if (keep[name] && source[name].revision == entry.revision) || e.usesRAMLocked(name) {
			continue
		}
		// Move out of the visible Hub namespace while admission is locked.
		// Deletion can then run without holding up live lane operations.
		target := cacheModelDir(filepath.Join(r.home, "hub"), name)
		tmp, err := os.MkdirTemp(r.home, ".evicted-")
		if err != nil {
			continue
		}
		if os.Rename(target, filepath.Join(tmp, "model")) != nil {
			os.Remove(tmp)
			continue
		}
		delete(r.entries, name)
		e.mu.Unlock()
		_ = os.RemoveAll(tmp)
		e.mu.Lock()
	}
	first := r.first
	r.first = false
	e.mu.Unlock()
	room := func() bool {
		free := diskSpace(r.home)
		return number(memory()["available_mb"]) > floor && number(free["free_mb"]) > number(free["total_mb"])*.1
	}
	for _, c := range order {
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		_, exists := r.entries[c.name]
		now := time.Now()
		since, ok := r.since[c.name]
		if !ok {
			since = now
			r.since[c.name] = since
		}
		e.mu.Unlock()
		if exists || (!first && now.Sub(since) < 180*time.Second) {
			continue
		}
		disk := diskSpace(r.home)
		if float64(c.size)/mib > min(number(disk["free_mb"])-.1*number(disk["total_mb"]), number(memory()["available_mb"])-floor) {
			continue
		}
		tmp, err := os.MkdirTemp(r.home, ".copy-")
		if err != nil {
			return
		}
		err = copyRAMSnapshot(ctx, cacheModelDir(r.source, c.name), tmp, room)
		if err == nil {
			if info, ok := cacheInventory(tmp); !ok || info.revision != source[c.name].revision {
				err = errors.New("source changed during copy")
			} else {
				target := cacheModelDir(filepath.Join(r.home, "hub"), c.name)
				e.mu.Lock()
				if err = os.Rename(tmp, target); err == nil {
					r.entries[c.name] = info
				}
				e.mu.Unlock()
			}
		}
		_ = os.RemoveAll(tmp)
		if err != nil && ctx.Err() == nil {
			log.Printf("RAM cache skipped %q: %v", c.name, err)
		}
	}
}

func (e *laneEngine) ramLoop(ctx context.Context) {
	if e.ram == nil {
		return
	}
	timer := time.NewTicker(time.Minute)
	defer timer.Stop()
	for {
		e.replanRAM(ctx, device.HostMemory, device.Disk)
		e.mu.Lock()
		changed := e.changed
		rev := e.revision
		e.mu.Unlock()
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				break wait
			case <-changed:
				e.mu.Lock()
				current := e.revision
				changed = e.changed
				e.mu.Unlock()
				if current != rev {
					break wait
				}
			}
		}
	}
}
