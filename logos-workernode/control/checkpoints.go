package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"logos.local/worker/lane"
)

const shardMarker = ".logos_sharded_complete"

var unsafeRevision = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// Share the layout with sharded_checkpoint.py. The converted directory can
// contain executable files from the repository as well as model weights.
func (s modelSource) shardDirectory(base string, tp int) string {
	if s.subfolder != "" {
		base = filepath.Join(base, "folder-"+digest(s.subfolder))
	}
	if s.revision != "" || s.codeRevision != "" {
		part := "rev-" + unsafeRevision.ReplaceAllString(cmp.Or(s.revision, "default"), "_")
		if s.codeRevision != "" && s.codeRevision != s.revision {
			part += "-code-" + unsafeRevision.ReplaceAllString(s.codeRevision, "_")
		}
		base = filepath.Join(base, part)
	}
	return filepath.Join(base, "tp"+strconv.Itoa(tp))
}

func (e *laneEngine) prepareShards(ctx context.Context, c lane.Config, afterCalibration bool) (path string, err error) {
	e.mu.Lock()
	v := e.cfg.Engines.VLLM
	root := cmp.Or(os.Getenv("LOGOS_WORKER_CACHE_ROOT"), e.cfg.Worker.Cache, e.cfg.Worker.Models)
	version := e.version
	source, err := e.modelSourceLocked(c.Model, c.Engine.Args)
	var env map[string]string
	if source.subfolder != "" {
		env = e.snapshotEnvLocked(c.Engine.Env)
	}
	e.mu.Unlock()
	if err != nil {
		return "", err
	}
	enabled := v.Shard
	if c.Engine.Shard != nil {
		enabled = *c.Engine.Shard
	}
	if !enabled || c.Engine.TP < max(2, v.ShardMinTP) || root == "" || strings.TrimSpace(c.Engine.Speculative) != "" {
		return "", nil
	}
	for _, s := range c.Engine.Args {
		flag, _, _ := strings.Cut(s, "=")
		if flag == "-sc" || strings.HasPrefix(strings.ReplaceAll(flag, "_", "-"), "--speculative-config") {
			return "", nil
		}
	}
	name := strings.NewReplacer("/", "__", ":", "__").Replace(c.Model)
	if !filepath.IsLocal(name) || name == "." {
		return "", errors.New("invalid sharded model directory")
	}
	target := source.shardDirectory(filepath.Join(root, ".sharded_cache", name), c.Engine.TP)
	ready := func() bool {
		st, err := os.Stat(filepath.Join(target, shardMarker))
		return err == nil && st.Mode().IsRegular()
	}
	if ready() {
		return target, nil
	}
	if !afterCalibration && !v.ConvertOnSpawn {
		return "", nil
	}
	if b, e := os.ReadFile(target + ".rejected"); e == nil {
		var rec map[string]any
		_ = json.Unmarshal(b, &rec)
		old := stringField(rec, "vllm_version")
		if old == "" || version == "unknown" || version == "" || old == version {
			return "", nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(target+".lock", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if ready() {
		return target, nil
	}
	tmp, err := os.MkdirTemp(filepath.Dir(target), ".converting-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if afterCalibration {
		detail := fmt.Sprintf("tp=%d", c.Engine.TP)
		e.calibrationEvent("sharded_conversion_started", c.Model, detail)
		defer func() {
			event := "sharded_conversion_completed"
			if err != nil {
				event = "sharded_conversion_failed"
				detail += " " + err.Error()
			}
			e.calibrationEvent(event, c.Model, detail)
		}()
	}
	bin := c.Engine.Binary
	if path, e := exec.LookPath(bin); e == nil {
		bin = path
	}
	interpreter := filepath.Join(filepath.Dir(bin), "python")
	if st, e := os.Stat(interpreter); e != nil || !st.Mode().IsRegular() {
		interpreter = "/opt/venv/bin/python"
	}
	model := c.Model
	if source.subfolder != "" {
		model, err = ensureSubfolder(ctx, c.Model, source, env)
		if err != nil {
			return "", err
		}
	}
	args := []string{"/app/logos_worker_node/_sharded_convert.py", "--model", model, "--tensor-parallel-size", strconv.Itoa(c.Engine.TP), "--output", tmp, "--dtype", cmp.Or(c.Engine.Dtype, "auto"), "--max-file-size", strconv.FormatInt(v.ShardBytes, 10)}
	if c.Engine.Quant != "" {
		args = append(args, "--quantization", c.Engine.Quant)
	}
	if source.trust {
		args = append(args, "--trust-remote-code")
	}
	if source.revision != "" {
		args = append(args, "--revision", source.revision)
	}
	if source.codeRevision != "" {
		args = append(args, "--code-revision", source.codeRevision)
	}
	deadline, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	cmd := exec.CommandContext(deadline, interpreter, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = os.Environ()
	if endpoint, ok := c.Engine.Env["HF_ENDPOINT"]; ok && endpoint != os.Getenv("HF_ENDPOINT") {
		cmd.Env = append(cmd.Env, "HF_TOKEN=")
	}
	cmd.Env = append(cmd.Env, "CUDA_DEVICE_ORDER=PCI_BUS_ID", "HF_HOME="+cmp.Or(os.Getenv("HF_HOME"), filepath.Join(root, ".hf_cache")))
	if c.GPUs != "" && c.GPUs != "all" {
		cmd.Env = append(cmd.Env, "CUDA_VISIBLE_DEVICES="+c.GPUs)
	}
	if !v.NCCLP2P {
		cmd.Env = append(cmd.Env, "NCCL_P2P_DISABLE=1")
	}
	for k, val := range c.Engine.Env {
		cmd.Env = append(cmd.Env, k+"="+val)
	}
	// A conversion lock may have been held while the approval was revoked.
	e.mu.Lock()
	if _, err = e.modelSourceLocked(c.Model, c.Engine.Args); err == nil {
		err = cmd.Start()
	}
	e.mu.Unlock()
	if err != nil {
		return "", err
	}
	if err = cmd.Wait(); err != nil {
		return "", err
	}
	hasShards := false
	for _, ext := range []string{"*.safetensors", "*.bin", "*.pt"} {
		files, _ := filepath.Glob(filepath.Join(tmp, ext))
		if len(files) > 0 {
			hasShards = true
			break
		}
	}
	if !hasShards {
		return "", errors.New("vLLM conversion did not write any shards")
	}
	marker := fmt.Sprintf("model=%s\ntp=%d\nrevision=%s\ncode_revision=%s\n", c.Model, c.Engine.TP, source.revision, source.codeRevision)
	if err = os.WriteFile(filepath.Join(tmp, shardMarker), []byte(marker), 0644); err != nil {
		return "", err
	}
	// Older converters may have left an incomplete directory. Keep it until
	// the replacement has been fully written, then retire it under the lock.
	if _, e := os.Lstat(target); e == nil {
		if err = os.Rename(target, tmp+".previous"); err != nil {
			return "", err
		}
		defer os.RemoveAll(tmp + ".previous")
	}
	if err = os.Rename(tmp, target); err != nil {
		return "", err
	}
	return target, nil
}

var reportedConcurrency = regexp.MustCompile(`Maximum concurrency for [0-9,]+ tokens per request:\s*([0-9.]+)x`)

type recentOutput struct {
	parallel atomic.Int64
	mu       sync.Mutex
	bytes    []byte
}

func (r *recentOutput) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	const size = 32768
	r.bytes = append(r.bytes, b...)
	if len(r.bytes) > size {
		r.bytes = slices.Clone(r.bytes[len(r.bytes)-size:])
	}
	if r.parallel.Load() == 0 {
		if m := reportedConcurrency.FindSubmatch(r.bytes); len(m) == 2 {
			if n, err := strconv.ParseFloat(string(m[1]), 64); err == nil && n >= 0 {
				r.parallel.Store(max(1, int64(n)))
			}
		}
	}
	return len(b), nil
}
func (r *recentOutput) fatalCUDA() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := bytes.ToLower(r.bytes)
	for _, s := range []string{"cuda-capable device(s) is/are busy or unavailable", "all cuda-capable devices are busy or unavailable", "nccl warn cuda failure", "cuda error: out of memory"} {
		if bytes.Contains(b, []byte(s)) {
			return true
		}
	}
	return false
}

func (r *recentOutput) shardFailure() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := bytes.ToLower(r.bytes)
	for _, msg := range []string{"sharded_state_loader.py", "only pre-sharded checkpoints are currently supported", "could not find checkpoint files"} {
		if bytes.Contains(b, []byte(msg)) {
			return true
		}
	}
	return false
}

func (e *laneEngine) rejectShards(path string) {
	b, _ := json.Marshal(map[string]string{"vllm_version": e.version, "reason": "vLLM rejected the pre-sharded checkpoint", "at": time.Now().UTC().Format(time.RFC3339)})
	temp, err := os.CreateTemp(filepath.Dir(path), ".rejected-")
	if err == nil {
		defer os.Remove(temp.Name())
		_, err = temp.Write(b)
		_ = temp.Close()
		if err == nil {
			err = os.Rename(temp.Name(), path+".rejected")
		}
	}
	if err == nil {
		err = os.Remove(filepath.Join(path, shardMarker))
	}
	if err != nil {
		log.Print("Could not invalidate rejected sharded checkpoint: ", err)
	}
}
