package main

import (
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"logos.local/worker/device"
)

var objectHash = regexp.MustCompile("^[0-9a-f]{40}([0-9a-f]{24})?$")

type modelFile struct {
	name, hash string
	bytes      int64
	lfs        bool
}
type modelSnapshot struct {
	hash  string
	files []modelFile
	size  int64
}

func hubInventory(ctx context.Context, endpoint, model string) (modelSnapshot, error) {
	return hubRevision(ctx, endpoint, model, "main", os.Getenv("HF_TOKEN"))
}
func hubRevision(ctx context.Context, endpoint, model, revision, token string) (modelSnapshot, error) {
	return hubRevisionFiles(ctx, endpoint, model, revision, token, "")
}

func hubRevisionFiles(ctx context.Context, endpoint, model, revision, token, folder string) (modelSnapshot, error) {
	var out modelSnapshot
	path, err := modelHubPath(model)
	if err != nil {
		return out, err
	}
	route := "/api/models/" + path
	if revision != "main" {
		route += "/revision/" + url.PathEscape(revision)
	}
	body, _, _, err := hubJSONToken(ctx, endpoint, route+"?blobs=true", token)
	if err != nil {
		return out, err
	}
	out.hash = stringField(body, "sha")
	if !objectHash.MatchString(out.hash) {
		return out, errors.New("invalid model revision")
	}
	if objectHash.MatchString(revision) && revision != out.hash {
		return out, errors.New("model hub returned a different commit than the pinned revision")
	}
	rows, ok := body["siblings"].([]any)
	if !ok {
		return out, errors.New("missing file inventory")
	}
	for _, raw := range rows {
		r := object(raw)
		name := stringField(r, "rfilename")
		// Only account for files in the requested checkpoint. The default
		// prefetch skips the redundant original weights of converted repos.
		if folder != "" && !strings.HasPrefix(name, folder+"/") || folder == "" && strings.HasPrefix(name, "original/") {
			continue
		}
		if name == "" || !filepath.IsLocal(name) || filepath.Clean(name) != name || strings.ContainsAny(name, "\\\x00") {
			return out, errors.New("invalid model file path")
		}
		s, ok := r["size"].(json.Number)
		if !ok {
			return out, errors.New("unknown snapshot download size")
		}
		n, err := s.Int64()
		if err != nil || n < 0 || n > int64(^uint64(0)>>1)-out.size {
			return out, errors.New("invalid file size")
		}
		h := stringField(r, "blobId")
		lfs := object(r["lfs"])
		if lfs != nil {
			h = stringField(lfs, "sha256")
		}
		if !objectHash.MatchString(h) || len(h) != 40 && lfs == nil || len(h) != 64 && lfs != nil {
			return out, errors.New("invalid content digest")
		}
		out.files = append(out.files, modelFile{name, h, n, lfs != nil})
		out.size += n
	}
	if len(out.files) == 0 {
		if folder != "" {
			return out, fmt.Errorf("no checkpoint files found in %q at revision %q", folder, revision)
		}
		return out, errors.New("empty snapshot")
	}
	return out, nil
}

func cacheModelDir(hub, model string) string {
	return filepath.Join(hub, "models--"+strings.ReplaceAll(model, "/", "--"))
}

func existingSnapshot(hub, model string) string {
	return cachedRevision(hub, model, "main")
}

func validRevision(revision string) bool {
	return filepath.IsLocal(revision) && filepath.Clean(revision) == revision && revision != "."
}

func cachedRevision(hub, model, rev string) string {
	if _, err := modelHubPath(model); err != nil || !validRevision(rev) {
		return ""
	}
	dir := cacheModelDir(hub, model)
	if !objectHash.MatchString(rev) {
		b, _ := os.ReadFile(filepath.Join(dir, "refs", rev))
		rev = strings.TrimSpace(string(b))
	}
	if !objectHash.MatchString(rev) {
		return ""
	}
	snap := filepath.Join(dir, "snapshots", rev)
	if d, err := os.Stat(snap); err == nil && d.IsDir() {
		return snap
	}
	return ""
}

func downloadBlob(ctx context.Context, dir, remote, token string, file modelFile) error {
	target := filepath.Join(dir, file.hash)
	if st, err := os.Stat(target); err == nil && st.Mode().IsRegular() && st.Size() == file.bytes {
		return nil
	}
	dst, err := os.CreateTemp(dir, ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(dst.Name())
	defer dst.Close()
	req, err := http.NewRequestWithContext(ctx, "GET", remote, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 8 {
			return errors.New("too many model download redirects")
		}
		if via[0].URL.Scheme == "https" && r.URL.Scheme != "https" {
			return errors.New("insecure download redirect")
		}
		if r.URL.Host != via[0].URL.Host {
			r.Header.Del("Authorization")
		}
		return nil
	}}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("model download connection failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("model download returned HTTP %d", res.StatusCode)
	}
	// LFS uses the raw SHA-256. A Git blob ID includes its object header.
	var h hash.Hash = sha256.New()
	if !file.lfs {
		h = sha1.New()
		fmt.Fprintf(h, "blob %d%c", file.bytes, 0)
	}
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(res.Body, file.bytes+1))
	if err != nil {
		return err
	}
	if n != file.bytes || hex.EncodeToString(h.Sum(nil)) != file.hash {
		return errors.New("model file failed size or hash verification")
	}
	if err = dst.Sync(); err != nil {
		return err
	}
	if err = dst.Close(); err != nil {
		return err
	}
	return os.Rename(dst.Name(), target)
}

func persistModel(ctx context.Context, endpoint, hub, model string, inventory modelSnapshot) error {
	return persistRevision(ctx, endpoint, hub, model, "main", os.Getenv("HF_TOKEN"), inventory)
}
func persistRevision(ctx context.Context, endpoint, hub, model, revision, token string, inventory modelSnapshot) error {
	if !validRevision(revision) {
		return errors.New("invalid model revision")
	}
	if _, err := modelHubPath(model); err != nil {
		return err
	}
	dir := cacheModelDir(hub, model)
	blobs := filepath.Join(dir, "blobs")
	snap := filepath.Join(dir, "snapshots", inventory.hash)
	for _, path := range []string{blobs, snap, filepath.Join(dir, "refs")} {
		if err := os.MkdirAll(path, 0755); err != nil {
			return err
		}
	}
	for _, f := range inventory.files {
		components := strings.Split(f.name, "/")
		for i, part := range components {
			components[i] = url.PathEscape(part)
		}
		remote := strings.TrimRight(endpoint, "/") + "/" + model + "/resolve/" + inventory.hash + "/" + strings.Join(components, "/")
		if err := downloadBlob(ctx, blobs, remote, token, f); err != nil {
			return err
		}
		link := filepath.Join(snap, f.name)
		if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
			return err
		}
		rel, err := filepath.Rel(filepath.Dir(link), filepath.Join(blobs, f.hash))
		if err != nil {
			return err
		}
		if prior, err := os.Readlink(link); err == nil && prior == rel {
			continue
		}
		if err = os.Symlink(rel, link); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if prior, err := os.Stat(link); err != nil || !prior.Mode().IsRegular() || prior.Size() != f.bytes {
			return errors.New("snapshot contains conflicting file")
		}
	}
	return writeSnapshotFile(filepath.Join(dir, "refs", revision), []byte(inventory.hash))
}

func writeSnapshotFile(path string, contents []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(contents); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (e *laneEngine) enqueueModelsLocked(models []string) {
	if !e.cfg.Worker.Prefetch || e.modelWake == nil {
		return
	}
	for _, m := range models {
		if !slices.Contains(e.modelQueue, m) {
			e.modelQueue = append(e.modelQueue, m)
		}
	}
	select {
	case e.modelWake <- struct{}{}:
	default:
	}
}
func hubOffline(value string) bool {
	b, _ := strconv.ParseBool(value)
	return b || strings.EqualFold(value, "yes") || strings.EqualFold(value, "on")
}

func (e *laneEngine) prefetch(ctx context.Context) {
	if hubOffline(os.Getenv("HF_HUB_OFFLINE")) {
		return
	}
	for ctx.Err() == nil {
		e.mu.Lock()
		if len(e.modelQueue) == 0 {
			e.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-e.modelWake:
				continue
			}
		}
		model := e.modelQueue[0]
		e.modelQueue = e.modelQueue[1:]
		e.fetchingModel = model
		plan := e.planLocked(model)
		env := e.snapshotEnvLocked(plan["env_overrides"])
		args, ok := textList(plan["extra_args"])
		source, err := e.modelSourceLocked(model, args)
		if !ok && plan["extra_args"] != nil {
			err = errors.New("extra_args must be a list of strings")
		}
		e.mu.Unlock()
		if err == nil {
			err = prefetchModel(ctx, model, source, env)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("Model %q prefetch skipped: %v", model, err)
		}
		e.mu.Lock()
		e.fetchingModel = ""
		e.mu.Unlock()
	}
}

func prefetchModel(ctx context.Context, model string, source modelSource, env map[string]string) error {
	if hubOffline(env["HF_HUB_OFFLINE"]) {
		return nil
	}
	if source.subfolder != "" {
		_, err := ensureSubfolder(ctx, model, source, env)
		return err
	}
	hub := cmp.Or(env["HF_HUB_CACHE"], filepath.Join(env["HF_HOME"], "hub"))
	revision := cmp.Or(source.revision, "main")
	if !validRevision(revision) {
		return errors.New("invalid model revision")
	}
	if cachedRevision(hub, model, revision) != "" {
		return nil
	}
	endpoint := cmp.Or(env["HF_ENDPOINT"], "https://huggingface.co")
	inv, err := hubRevision(ctx, endpoint, model, revision, env["HF_TOKEN"])
	if err != nil {
		return err
	}
	// A multi-format repository can hold several complete copies. Wait
	// for an operator to choose one before downloading the weights.
	root, nested := false, false
	for _, f := range inv.files {
		root = root || f.name == "config.json"
		nested = nested || strings.HasSuffix(f.name, "/config.json")
	}
	if !root && nested {
		return errors.New("no root config.json; select a checkpoint directory with --hf-subfolder")
	}
	return downloadSnapshot(ctx, endpoint, hub, model, revision, env["HF_TOKEN"], inv)
}

var snapshotDisk = device.Disk

func downloadSnapshot(ctx context.Context, endpoint, hub, model, revision, token string, inv modelSnapshot) error {
	// Partial Hub snapshots share content-addressed blobs across revisions.
	// Only reserve space for files that still have to be downloaded.
	var needed int64
	blobs := filepath.Join(cacheModelDir(hub, model), "blobs")
	seen := map[string]bool{}
	for _, f := range inv.files {
		if seen[f.hash] {
			continue
		}
		seen[f.hash] = true
		st, err := os.Stat(filepath.Join(blobs, f.hash))
		if err != nil || !st.Mode().IsRegular() || st.Size() != f.bytes {
			needed += f.bytes
		}
	}
	usage := snapshotDisk(hub)
	if needed > 0 && float64(needed)/mib > number(usage["free_mb"])-max(1024, number(usage["total_mb"])*.05) {
		return errors.New("insufficient free disk for model and operational reserve")
	}
	return persistRevision(ctx, endpoint, hub, model, revision, token, inv)
}
