package inferencejobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"github.com/lib/pq"
	"logos.local/orchestrator/protocols"
)

// Native workers may adopt pending work. A lost owner of running work might
// already have called a provider, so its work is settled without redispatch.
const claimSQL = `WITH next AS (
 SELECT id FROM jobs WHERE status='pending' AND request_payload->>'executor'='logos-local-inference-v1'
 AND (request_payload->>'upload_owner' IS NULL OR request_payload->>'upload_owner'=$1::text)
 ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1)
 UPDATE jobs j SET status='running',updated_at=clock_timestamp(),
 request_payload=jsonb_set(j.request_payload,'{orchestrator_owner}',to_jsonb($1::text))
 FROM next WHERE j.id=next.id RETURNING j.id,j.api_key_id,j.team_id,j.request_payload`

type work struct {
	id        int64
	key, team sql.NullInt64
	payload   []byte
}

func (a *API) claim(ctx context.Context) (work, error) {
	var job work
	err := a.db.QueryRowContext(ctx, claimSQL, a.installation).Scan(&job.id, &job.key, &job.team, &job.payload)
	return job, err
}

func (a *API) maintain(ctx context.Context, active map[int64]bool) error {
	// Every running row owned by this process is guarded by Run's wait group.
	// Periodic renewal is batched across its jobs. Never renew another owner.
	_, err := a.db.ExecContext(ctx, `UPDATE jobs SET updated_at=clock_timestamp()
 WHERE request_payload->>'executor'='logos-local-inference-v1' AND
 ((status='running' AND request_payload->>'orchestrator_owner'=$1 AND id=ANY($2::integer[]))
  OR (status='pending' AND request_payload->>'upload_owner'=$1))`, a.installation, pq.Array(slices.Collect(maps.Keys(active))))
	if err != nil {
		return err
	}
	_, err = a.db.ExecContext(ctx, `UPDATE jobs SET status='failed',updated_at=clock_timestamp(),error_message='Local inference job interrupted'
 WHERE (status='running' OR (status='pending' AND request_payload->>'upload_owner' IS NOT NULL))
 AND request_payload->>'executor'='logos-local-inference-v1' AND updated_at<clock_timestamp()-interval '90 seconds'`)
	if err != nil {
		return err
	}
	return a.uploads.prune(ctx, a.db)
}
func (a *API) Run(ctx context.Context) {
	defer a.active.Wait()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	live := map[int64]bool{}
	a.signal()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.maintain(ctx, live); err != nil && ctx.Err() == nil {
				log.Printf("maintain local inference jobs: %T", err)
			}
		case <-a.wake:
		case id := <-a.finished:
			delete(live, id)
		}
		for ctx.Err() == nil && len(live) < cap(a.finished) {
			job, err := a.claim(ctx)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("claim local inference job: %T", err)
				}
				break
			}
			live[job.id] = true
			a.active.Go(func() {
				defer func() { a.finished <- job.id }()
				a.process(ctx, job)
			})
		}
	}
}

type resultWriter struct {
	header   http.Header
	code     int
	body     bytes.Buffer
	overflow bool
}

func (r *resultWriter) Header() http.Header { return r.header }
func (r *resultWriter) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}
func (r *resultWriter) Write(p []byte) (int, error) {
	r.WriteHeader(200)
	if len(p) > maxBody-r.body.Len() {
		r.overflow = true
		return 0, errors.New("job result exceeds storage limit")
	}
	return r.body.Write(p)
}

func (a *API) dispatch(ctx context.Context, job work) (result any, failure string) {
	defer func() {
		if recover() != nil {
			result = nil
			failure = "Local inference job interrupted"
		}
	}()
	var doc snapshot
	d := json.NewDecoder(bytes.NewReader(job.payload))
	d.UseNumber()
	if err := d.Decode(&doc); err != nil || doc.Executor != native {
		return nil, "Job owner is no longer available"
	}
	var upload *protocols.Upload
	if doc.UploadID != "" {
		if doc.UploadOwner != a.installation {
			return nil, "Job upload is no longer available"
		}
		upload = a.uploads.take(doc.UploadID)
		if upload == nil {
			return nil, "Job upload is no longer available"
		}
	}
	if !job.key.Valid || int64(doc.KeyID) != job.key.Int64 {
		return nil, "Job owner is no longer available"
	}
	lookup := a.keys.BatchKey
	if doc.Agent {
		lookup = a.keys.Agent
	}
	caller, err := lookup(ctx, doc.KeyID)
	if err != nil || caller.ID != doc.KeyID || (doc.Team != nil) != job.team.Valid ||
		(caller.Team != nil) != job.team.Valid || caller.Team != nil && (*caller.Team != *doc.Team || int64(*caller.Team) != job.team.Int64) {
		return nil, "Job owner is no longer available"
	}
	payload := doc.Body
	if len(doc.FullBody) > 0 {
		payload, err = decodeObject(doc.FullBody)
	}
	if err != nil || payload == nil {
		return nil, "Invalid stored job body"
	}
	requested, _ := payload["model"].(string)
	ctx = protocols.WithJobRequestedModel(ctx, requested)
	req, err := http.NewRequestWithContext(protocols.WithJobModel(ctx, doc.ModelID), http.MethodPost, "http://local/"+doc.Path, nil)
	if err != nil {
		return nil, "Invalid stored job operation"
	}
	req.Header.Set("Content-Type", "application/json")
	if err := protocols.ForwardBody(req, payload, upload, doc.Model, true); err != nil {
		if upload != nil {
			return nil, "Invalid stored audio job"
		}
		return nil, "Invalid stored job body"
	}
	for _, field := range []string{"x-logos-workflow-tag", "logos-workflow-tag", "logos-context", "logos-logging", "logos_logging", "x-logos-provider", "x-logos-gateway-local-deployment", "anthropic-version", "anthropic-beta"} {
		if value := doc.Headers[field]; value != "" {
			req.Header.Set(field, value)
		}
	}
	if doc.ProviderID > 0 && req.Header.Get("X-Logos-Gateway-Local-Deployment") == "" {
		// An automatic choice with one eligible provider is still a candidate
		// list. A caller-supplied provider or explicit gateway pin forbids reuse.
		req.Header.Set("X-Logos-Gateway-Local-Deployment", fmt.Sprintf("%d/~%d", doc.ModelID, doc.ProviderID))
	}
	if ip, e := netip.ParseAddr(doc.ClientIP); e == nil {
		req.RemoteAddr = net.JoinHostPort(ip.String(), "0")
	}
	output := &resultWriter{header: make(http.Header)}
	a.execute(output, req, caller)
	if output.overflow {
		return nil, "Inference result exceeds storage limit"
	}
	if output.code == 0 {
		output.code = 200
	}
	rawResult := output.body.Bytes()
	if !json.Valid(rawResult) {
		return nil, "Invalid local inference response"
	}
	var data any = json.RawMessage(rawResult)
	if bytes.Contains(rawResult, []byte(`\u0000`)) {
		var doc any
		d := json.NewDecoder(bytes.NewReader(rawResult))
		d.UseNumber()
		if err := d.Decode(&doc); err != nil {
			return nil, "Invalid local inference response"
		}
		data = stripNUL(doc)
	}
	return map[string]any{"status_code": output.code, "data": data}, ""
}

func (a *API) process(life context.Context, job work) {
	result, failure := a.dispatch(life, job)
	if life.Err() != nil {
		result = nil
		failure = "Local inference job interrupted"
	}
	status := "success"
	var saved any
	if failure != "" {
		status = "failed"
	} else {
		b, err := json.Marshal(result)
		if err != nil {
			status = "failed"
			failure = "Invalid local inference result"
		} else {
			saved = string(b)
		}
	}
	finish, stop := context.WithTimeout(context.WithoutCancel(life), 20*time.Second)
	defer stop()
	for delay := 100 * time.Millisecond; ; delay = min(delay*2, 2*time.Second) {
		_, err := a.db.ExecContext(finish, `UPDATE jobs SET status=$2,result_payload=$3::jsonb,
 error_message=nullif($4,''),updated_at=clock_timestamp() WHERE id=$1 AND status='running' AND request_payload->>'orchestrator_owner'=$5`,
			job.id, status, saved, failure, a.installation)
		if err == nil {
			return
		}
		select {
		case <-finish.Done():
			log.Printf("could not settle local inference job %d: %T", job.id, err)
			return
		case <-time.After(delay):
		}
	}
}
