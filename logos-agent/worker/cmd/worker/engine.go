package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const ownerLabel = "logos.agent.worker-installation"

type engine struct {
	http      *http.Client
	owner     string
	usageLock sync.Mutex
	usageAt   time.Time
	usage     map[string]*int64
}
type containerRow struct {
	ID     string `json:"Id"`
	State  string
	Labels map[string]string
	Mounts []struct{ Source string }
}

// An omitted or null ExitCode cannot establish a successful exit.
type containerInspection struct {
	State struct {
		Status   string
		ExitCode *int
	}
}

func (c containerInspection) finished() bool {
	return c.State.Status == "exited" || c.State.Status == "dead"
}

type volume struct {
	Name       string
	Labels     map[string]string
	Mountpoint string
}
type engineInfo struct {
	ID       string
	MemTotal int64
}

func newEngine(owner string) *engine {
	socket := env("LOGOS_AGENT_DOCKER_SOCKET", "/var/run/docker.sock")
	dialer := new(net.Dialer)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", socket)
	}, MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second}
	return &engine{http: &http.Client{Transport: transport, Timeout: 30 * time.Second}, owner: owner}
}
func (e *engine) request(ctx context.Context, method, path string, payload, result any) error {
	var b []byte
	var err error
	if payload != nil {
		b, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker/v1.45"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := e.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return &httpStatus{code: res.StatusCode}
	}
	if result != nil {
		decoder := json.NewDecoder(res.Body)
		decoder.UseNumber()
		return decoder.Decode(result)
	}
	_, err = io.Copy(io.Discard, res.Body)
	return err
}
func statusIs(err error, status int) bool {
	var s *httpStatus
	return errors.As(err, &s) && s.code == status
}
func (e *engine) volume(ctx context.Context, name string, labels map[string]string) (volume, error) {
	var v volume
	p := "/volumes/" + url.PathEscape(name)
	err := e.request(ctx, "GET", p, nil, &v)
	if !statusIs(err, 404) {
		return v, err
	}
	if err = e.request(ctx, "POST", "/volumes/create", record{"Name": name, "Labels": labels}, nil); err != nil {
		return v, err
	}
	err = e.request(ctx, "GET", p, nil, &v)
	return v, err
}
func (e *engine) bind(ctx context.Context, dir string, info engineInfo) error {
	v, err := e.volume(ctx, "logos_agent_worker_engine_owner", map[string]string{ownerLabel: e.owner})
	if err != nil {
		return err
	}
	if v.Labels[ownerLabel] != e.owner {
		return errors.New("this Docker engine belongs to another worker installation")
	}
	if info.ID == "" {
		return errors.New("worker Docker engine did not provide its ID")
	}
	path := filepath.Join(dir, ".docker-engine")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return writeAtomic(path, []byte(info.ID), 0644)
	}
	if err != nil {
		return err
	}
	if string(b) != info.ID {
		return errors.New("worker identity is bound to another Docker engine")
	}
	return nil
}
func (e *engine) network(ctx context.Context, name string, internal bool) error {
	var existing struct{ Internal bool }
	err := e.request(ctx, "GET", "/networks/"+url.PathEscape(name), nil, &existing)
	if err == nil {
		if existing.Internal != internal {
			return fmt.Errorf("Docker network %q must have Internal=%t", name, internal)
		}
		return nil
	}
	if !statusIs(err, 404) {
		return err
	}
	return e.request(ctx, "POST", "/networks/create", record{"Name": name, "Driver": "bridge", "Internal": internal, "Labels": record{"logos.agent": "session-network"}}, nil)
}
func (e *engine) containers(ctx context.Context, all bool) ([]containerRow, error) {
	filter, _ := json.Marshal(record{"label": []string{"logos.agent.managed=true", ownerLabel + "=" + e.owner}})
	q := url.Values{"all": {strconv.FormatBool(all)}, "filters": {string(filter)}}
	var rows []containerRow
	err := e.request(ctx, "GET", "/containers/json?"+q.Encode(), nil, &rows)
	for _, row := range rows {
		if row.Labels[ownerLabel] != e.owner || row.Labels["logos.agent.managed"] != "true" {
			return nil, errors.New("Docker returned a container outside this installation")
		}
	}
	return rows, err
}
func (e *engine) healthy(ctx context.Context, image string) bool {
	return e.request(ctx, "GET", "/_ping", nil, nil) == nil && e.request(ctx, "GET", "/images/"+image+"/json", nil, nil) == nil
}
func (e *engine) sample(ctx context.Context) (map[int64]int64, error) {
	rows, err := e.containers(ctx, false)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var calls sync.WaitGroup
	limit := make(chan struct{}, 8)
	totals := map[int64]int64{}
	incomplete := map[int64]bool{}
	for _, row := range rows {
		id, err := strconv.ParseInt(row.Labels["logos.agent.session"], 10, 64)
		if err != nil || id <= 0 || (row.State != "running" && row.State != "paused") {
			continue
		}
		limit <- struct{}{}
		calls.Go(func() {
			defer func() { <-limit }()
			q, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			var report struct {
				Memory struct {
					Usage *int64 `json:"usage"`
				} `json:"memory_stats"`
			}
			err := e.request(q, "GET", "/containers/"+url.PathEscape(row.ID)+"/stats?stream=false&one-shot=true", nil, &report)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || report.Memory.Usage == nil || *report.Memory.Usage < 0 {
				incomplete[id] = true
			} else {
				totals[id] += *report.Memory.Usage
			}
		})
	}
	calls.Wait()
	for id := range incomplete {
		delete(totals, id)
	}
	return totals, nil
}
func (e *engine) volumeUsage(ctx context.Context) map[string]*int64 {
	e.usageLock.Lock()
	defer e.usageLock.Unlock()
	if time.Since(e.usageAt) < 90*time.Second {
		return e.usage
	}
	ctx, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	var report struct {
		Volumes []struct {
			Name      string
			UsageData struct{ Size *int64 }
		}
	}
	e.usage = nil
	if err := e.request(ctx, "GET", "/system/df?type=volume", nil, &report); err == nil {
		e.usage = map[string]*int64{}
		for _, v := range report.Volumes {
			if v.Name != "" {
				p := v.UsageData.Size
				if p != nil && *p < 0 {
					p = nil
				}
				e.usage[v.Name] = p
			}
		}
	}
	e.usageAt = time.Now()
	return e.usage
}
func filesystem(path string) any {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil || s.Blocks == 0 || s.Bsize < 1 || s.Bavail > s.Blocks {
		return nil
	}
	return record{"total_bytes": uint64(s.Blocks) * uint64(s.Bsize), "available_bytes": uint64(s.Bavail) * uint64(s.Bsize)}
}

type storageRequest struct {
	ID       int64  `json:"id"`
	Checkout string `json:"volume_name"`
	Name     string `json:"name"`
}

func (e *engine) storage(ctx context.Context, root string, rows []storageRequest) ([]byte, error) {
	sizes := map[int64]*int64{}
	if len(rows) > 0 {
		usage := e.volumeUsage(ctx)
		if usage != nil {
			for _, row := range rows {
				size := usage[row.Checkout]
				suffix, found := strings.CutPrefix(row.Checkout, "logos_agent_ws_")
				if !found {
					suffix = row.Name
				}
				cache, exists := usage["logos_agent_cache_"+suffix]
				if size == nil || (exists && cache == nil) {
					sizes[row.ID] = nil
				} else {
					total := *size
					if cache != nil {
						total += *cache
					}
					sizes[row.ID] = &total
				}
			}
		}
	}
	return json.Marshal(record{"workspace_used_bytes": sizes, "artifact_filesystem": filesystem(root)})
}
