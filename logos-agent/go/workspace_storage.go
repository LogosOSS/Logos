package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
)

type artifactFilesystem struct {
	Total     int64 `json:"total_bytes"`
	Available int64 `json:"available_bytes"`
}
type volumeUsage struct {
	Filesystem *artifactFilesystem `json:"artifact_filesystem"`
	Used       map[int64]*int64    `json:"workspace_used_bytes"`
}

func parseUsage(data []byte) (volumeUsage, bool) {
	out := volumeUsage{Used: map[int64]*int64{}}
	var raw map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&raw) != nil || raw == nil || dec.Decode(new(any)) != io.EOF {
		return out, false
	}
	if v := raw["artifact_filesystem"]; v != nil {
		fs, ok := v.(map[string]any)
		if !ok {
			return out, false
		}
		total, ok := intArg(fs["total_bytes"])
		if !ok || total <= 0 {
			return out, false
		}
		available, ok := intArg(fs["available_bytes"])
		if !ok || available < 0 {
			return out, false
		}
		out.Filesystem = &artifactFilesystem{total, available}
	}
	if v, present := raw["workspace_used_bytes"]; present {
		entries, ok := v.(map[string]any)
		if !ok {
			return out, false
		}
		for k, raw := range entries {
			id, err := strconv.ParseInt(k, 10, 64)
			if err != nil {
				return out, false
			}
			if raw == nil {
				out.Used[id] = nil
				continue
			}
			usage, ok := intArg(raw)
			if !ok {
				return out, false
			}
			out.Used[id] = &usage
		}
	}
	return out, true
}
func (a *agentAPI) workspaceStorage(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.Header().Set("Allow", "GET")
		reject(w, 405, "Method Not Allowed")
		return
	}
	if _, ok := a.requireOperator(w, r); !ok {
		return
	}
	ctx := r.Context()
	spaces, err := a.store.workspaces(ctx)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	worker, err := a.store.runner(ctx)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	if worker == nil || !worker.Healthy {
		respond(w, 200, volumeUsage{Used: map[int64]*int64{}})
		return
	}
	volumes := make([]map[string]any, 0, len(spaces))
	for _, space := range spaces {
		volumes = append(volumes, map[string]any{"id": space.ID, "name": space.Name, "volume_name": space.Volume})
	}
	answer, err := a.commands.call(ctx, worker.Owner, "storage", map[string]any{"workspaces": volumes})
	if err != nil {
		reject(w, 503, err.Error())
		return
	}
	if answer.status != 200 {
		reject(w, answer.status, "Worker data unavailable")
		return
	}
	usage, ok := parseUsage(answer.data)
	if !ok {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	respond(w, 200, usage)
}
