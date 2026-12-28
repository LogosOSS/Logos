package worker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	remoteRequired = "trust_remote_code_required"
	remoteUpdate   = "trust_remote_code_update"
)

type remoteCodeStore interface {
	RemoteCodeEntries(context.Context) ([]RemoteEntry, error)
	OpenPinNotices(context.Context) (map[int64]bool, error)
	RemoteCodeRejections(context.Context, []string) (map[string]string, error)
}

// RemoteCodeUpdates only announces changes. The model stays pinned until
// an admin saves a new approval in its configuration.
type RemoteCodeUpdates struct {
	store       remoteCodeStore
	registry    *Registry
	web, secret string
	client      http.Client
}

func NewRemoteCodeUpdates(store remoteCodeStore, registry *Registry) *RemoteCodeUpdates {
	u := &RemoteCodeUpdates{
		store: store, registry: registry,
		web:    strings.TrimRight(os.Getenv("LOGOS_WEBSERVICE_URL"), "/"),
		secret: os.Getenv("LOGOS_INTERNAL_SECRET"),
		client: http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if u.web != "" && u.secret != "" {
		registry.AnnounceRemoteCode = u.announce
		registry.ResolveRemoteCode = u.Resolve
	}
	return u
}

func (u *RemoteCodeUpdates) node(id int64) string {
	if snap, err := u.registry.Snapshot(id); err == nil && snap.Worker != "" {
		return snap.Worker
	}
	return strconv.FormatInt(id, 10)
}

func (u *RemoteCodeUpdates) post(ctx context.Context, suffix, key string, payload map[string]any) bool {
	if u.web == "" || u.secret == "" {
		return false
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.web+"/internal/notifications"+suffix, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+u.secret)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		// The webservice limits event keys to 180 characters.
		if len(key) > 180 {
			key = fmt.Sprintf("trust-remote-code:%x", sha256.Sum256([]byte(key)))
		}
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := u.client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	return res.StatusCode >= 200 && res.StatusCode < 300
}

func (u *RemoteCodeUpdates) publish(ctx context.Context, key, kind, title, body string, payload map[string]any) bool {
	return u.post(ctx, "", key, map[string]any{
		"type": kind, "title": limited(title, 255), "body": body, "payload": payload,
		"actor_user_id": nil, "targets": []map[string]string{{"kind": "role", "role": "logos_admin"}},
	})
}

func (u *RemoteCodeUpdates) announce(ctx context.Context, id int64, model string, revision int64) bool {
	node := u.node(id)
	return u.publish(ctx, fmt.Sprintf("trust-remote-code:%d:%s:%d", id, model, revision), remoteRequired,
		model+" needs approval to run custom code",
		"Calibration on "+node+" stopped. Review the code, then allow it for one commit in the model settings.",
		map[string]any{"provider_id": id, "node": node, "model": model})
}

// Resolve closes a worker-specific approval notice or, for provider zero,
// the newer-commit notice shared by all workers serving the model.
func (u *RemoteCodeUpdates) Resolve(ctx context.Context, provider int64, model string) {
	payload := map[string]any{"type": remoteUpdate, "model": model}
	if provider != 0 {
		payload["type"] = remoteRequired
		payload["provider_id"] = provider
	}
	if !u.post(ctx, "/resolve", "", payload) && ctx.Err() == nil {
		log.Print("Could not resolve a remote code notification")
	}
}

// Read only the public repository metadata. No deployment or Hub credentials
// accompany this request, and the HTTP client does not follow redirects.
func (u *RemoteCodeUpdates) latest(ctx context.Context, model string) string {
	if model == "" || strings.IndexFunc(model, unicode.IsControl) >= 0 {
		return ""
	}
	for part := range strings.SplitSeq(model, "/") {
		if part == "" || part == "." || part == ".." {
			return ""
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	endpoint := url.URL{Scheme: "https", Host: "huggingface.co", Path: "/api/models/" + model}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return ""
	}
	res, err := u.client.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	var info struct {
		SHA string `json:"sha"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&info) != nil || !remoteCommit.MatchString(info.SHA) {
		return ""
	}
	return info.SHA
}

type remotePin struct {
	provider int64
	commit   string
}

func (u *RemoteCodeUpdates) announceUpdate(ctx context.Context, model, latest string, pins []remotePin) bool {
	// Point to the lowest-numbered worker still using a different commit.
	var stale remotePin
	for _, pin := range pins {
		if pin.commit != latest && (stale.commit == "" || pin.provider < stale.provider) {
			stale = pin
		}
	}
	if stale.commit == "" {
		return false
	}
	node := u.node(stale.provider)
	body := fmt.Sprintf("%s runs commit %.12s. The latest commit is %.12s. Review the changes and approve the new commit or keep the current one.", node, stale.commit, latest)
	return u.publish(ctx, "trust-remote-code-update:"+model+":"+latest, remoteUpdate, model+" has a newer commit", body,
		map[string]any{"provider_id": stale.provider, "node": node, "model": model, "pinned": stale.commit, "latest": latest})
}

func (u *RemoteCodeUpdates) check(ctx context.Context) (int, error) {
	entries, err := u.store.RemoteCodeEntries(ctx)
	if err != nil {
		return 0, err
	}
	approved := map[string][]remotePin{}
	for _, entry := range entries {
		if pin := entry.pinnedCommit(); pin != "" {
			approved[entry.Model] = append(approved[entry.Model], remotePin{entry.Provider, pin})
		}
	}
	if len(approved) == 0 {
		return 0, nil
	}
	models := slices.Sorted(maps.Keys(approved))
	declined, err := u.store.RemoteCodeRejections(ctx, models)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, model := range models {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		latest := u.latest(ctx, model)
		if latest != "" && latest != declined[model] && u.announceUpdate(ctx, model, latest, approved[model]) {
			count++
		}
	}
	return count, ctx.Err()
}

func nextRemoteCheck(now time.Time, zone *time.Location) time.Time {
	year, month, day := now.In(zone).Date()
	due := time.Date(year, month, day, 6, 0, 0, 0, zone)
	if !due.After(now) {
		due = due.AddDate(0, 0, 1)
	}
	return due
}

func (u *RemoteCodeUpdates) Run(ctx context.Context) {
	if u.web == "" || u.secret == "" {
		return
	}
	zone, err := time.LoadLocation(cmp.Or(strings.TrimSpace(os.Getenv("LOGOS_MAINTENANCE_TIMEZONE")), "Europe/Berlin"))
	if err != nil {
		log.Print("Remote code check disabled because the maintenance timezone is invalid")
		return
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(nextRemoteCheck(time.Now(), zone))):
		}
		count, err := u.check(ctx)
		if err == nil {
			log.Printf("Checked approved custom code for newer commits: %d notice(s)", count)
		} else if ctx.Err() == nil {
			log.Print("Could not check approved custom code for newer commits")
		}
	}
}
