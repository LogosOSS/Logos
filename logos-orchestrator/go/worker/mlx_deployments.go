package worker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

const mlxAction = "update_mlx"

func (p Postgres) MLXWorkerKey(ctx context.Context, id int64) (string, error) {
	var key string
	err := p.DB.QueryRowContext(ctx, `SELECT coalesce(api_key,'') FROM providers WHERE id=$1 AND provider_type='logosnode'`, id).Scan(&key)
	return key, err
}

func (s *session) versionChecksum() *string {
	var version *string
	_ = json.Unmarshal(s.Runtime["version_checksum"], &version)
	return version
}

type mlxRelay struct {
	client   *http.Client
	base     string
	registry *Registry
	worker   *session
}

func (r *Registry) startMLXRelay(s *session) <-chan struct{} {
	base := strings.TrimRight(os.Getenv("LOGOS_WEBSERVICE_URL"), "/")
	if base == "" || r.MLXWorkerKey == nil {
		return nil
	}
	client := &http.Client{
		Transport:     &http.Transport{IdleConnTimeout: time.Minute},
		Timeout:       40 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	relay := mlxRelay{client, base, r, s}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer client.CloseIdleConnections()
		relay.run()
	}()
	return done
}

func (m mlxRelay) run() {
	ctx := m.worker.life
	for ctx.Err() == nil {
		m.registry.mu.Lock()
		enabled := m.registry.sessions[m.worker.Provider] == m.worker && m.worker.actions[mlxAction]
		version := m.worker.versionChecksum()
		m.registry.mu.Unlock()
		if !enabled {
			return
		}
		key, err := m.registry.MLXWorkerKey(ctx, m.worker.Provider)
		if errors.Is(err, sql.ErrNoRows) || err == nil && key == "" {
			return
		}
		if err == nil {
			err = m.poll(ctx, key, version)
		}
		if err != nil && ctx.Err() == nil {
			log.Print("Could not relay native MLX deployment orders. Retrying while connected.")
		}
		// The API returns an open order immediately until the updater reports.
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (m mlxRelay) poll(ctx context.Context, key string, version *string) error {
	request := map[string]any{"kind": "worker", "wait_s": 25, "native_mlx": true}
	if version != nil && *version != "" {
		request["version"] = *version
	}
	var response struct{ Orders []struct{ Kind, ID string } }
	if err := m.post(ctx, key, "poll", request, &response); err != nil {
		return err
	}
	for _, order := range response.Orders {
		if order.Kind != "worker" {
			continue
		}
		// The Mac fetches the order itself, so a delayed wake cannot install a cancelled tag.
		cmd, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		s := m.worker
		f, err := m.registry.commandGuarded(cmd, s.Provider, mlxAction, nil, s, func() bool { return s.actions[mlxAction] })
		if err != nil {
			return err
		}
		if f.Success {
			return nil
		}
		if !f.rejected {
			return errors.New("worker command failed without an explicit refusal")
		}
		refusal := map[string]string{"id": order.ID, "rejected": "The Mac could not reach the deployment API or start the updater. The worker was left running."}
		return m.post(ctx, key, "report", map[string]any{"kind": "worker", "deployments": []map[string]string{refusal}}, nil)
	}
	return nil
}

func (m mlxRelay) post(ctx context.Context, key, action string, payload, output any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.base+"/deployments/deployer/"+action, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("deployment API returned HTTP %d", res.StatusCode)
	}
	reader := io.LimitReader(res.Body, 1<<20)
	if output == nil {
		_, err = io.Copy(io.Discard, reader)
		return err
	}
	return json.NewDecoder(reader).Decode(output)
}
