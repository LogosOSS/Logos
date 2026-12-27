package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type batchProvider struct {
	id                                     int
	name, base, kind, auth, format, secret string
	capable                                sql.NullBool
	checked                                sql.NullTime
}

type batchRow interface{ Scan(...any) error }

func scanBatchProvider(row batchRow) (batchProvider, error) {
	var p batchProvider
	err := row.Scan(&p.id, &p.name, &p.base, &p.kind, &p.auth, &p.format, &p.secret, &p.capable, &p.checked)
	return p, err
}
func (g *Gateway) batchProvider(ctx context.Context, id int) (batchProvider, error) {
	return scanBatchProvider(g.db.QueryRowContext(ctx, `SELECT p.id,p.name,coalesce(p.base_url,''),coalesce(p.cloud_provider_type::text,''),
 coalesce(p.auth_name,''),coalesce(p.auth_format,''),coalesce(nullif(p.api_key,''),(SELECT mp.api_key FROM model_provider mp
 WHERE mp.provider_id=p.id AND nullif(mp.api_key,'') IS NOT NULL ORDER BY mp.id LIMIT 1),''),
 bc.supports_batch,bc.checked_at FROM providers p LEFT JOIN provider_batch_capability bc ON bc.provider_id=p.id
 WHERE p.id=$1`, id))
}
func (g *Gateway) batchGrant(ctx context.Context, key, id int) (batchProvider, error) {
	providers, err := g.permittedBatchProviders(ctx, key, &id)
	if err != nil {
		return batchProvider{}, err
	}
	if len(providers) == 0 {
		return batchProvider{}, sql.ErrNoRows
	}
	return providers[0], nil
}

func (g *Gateway) batchCandidates(ctx context.Context, key int) ([]batchProvider, error) {
	return g.permittedBatchProviders(ctx, key, nil)
}

func (g *Gateway) permittedBatchProviders(ctx context.Context, key int, id *int) ([]batchProvider, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT p.id,p.name,coalesce(p.base_url,''),coalesce(p.cloud_provider_type::text,''),
 coalesce(p.auth_name,''),coalesce(p.auth_format,''),coalesce(nullif(p.api_key,''),(SELECT mp.api_key FROM model_provider mp
 WHERE mp.provider_id=p.id AND nullif(mp.api_key,'') IS NOT NULL ORDER BY mp.id LIMIT 1),''),
 bc.supports_batch,bc.checked_at FROM providers p LEFT JOIN provider_batch_capability bc ON bc.provider_id=p.id
 WHERE p.provider_type='cloud' AND trim(coalesce(p.base_url,''))<>'' AND EXISTS (
 SELECT 1 FROM api_keys ak LEFT JOIN teams t ON t.id=ak.team_id WHERE ak.id=$1 AND ak.is_active AND
 (t.id IS NULL OR t.privacy_scope='WORLDWIDE') AND
 ((ak.use_custom_permissions AND EXISTS(SELECT 1 FROM allowed_key_provider_grants pg WHERE pg.api_key_id=ak.id AND pg.provider_id=p.id))
 OR (NOT ak.use_custom_permissions AND EXISTS(SELECT 1 FROM allowed_team_provider_grants pg WHERE pg.team_id=ak.team_id AND pg.provider_id=p.id))))
 AND ($2::integer IS NULL OR p.id=$2)
 ORDER BY p.id`, key, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []batchProvider
	for rows.Next() {
		p, err := scanBatchProvider(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, rows.Err()
}
func batchObjectID(s string) bool {
	return len(s) > 0 && len(s) <= 1024 && s != "." && s != ".." && !strings.ContainsAny(s, "/?#%\\\x00\r\n")
}
func (p batchProvider) requestURL(resource, id, sub, query string) (string, error) {
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(p.base), "/"))
	if err != nil || base.Hostname() == "" || base.User != nil || (base.Scheme != "http" && base.Scheme != "https") || base.RawQuery != "" || base.Fragment != "" {
		return "", batchFail(502, "batch_upstream_unreachable", "Invalid batch provider address")
	}
	if (id != "" && !batchObjectID(id)) || (resource != "batches" && resource != "files") || (sub != "" && sub != "content" && sub != "cancel") {
		return "", batchFail(400, "invalid_request_error", "Invalid batch object path")
	}
	if strings.EqualFold(p.kind, "azure") {
		base.Path = "/openai/v1"
		if version := strings.TrimSpace(os.Getenv("LOGOS_AZURE_BATCH_API_VERSION")); version != "" {
			base.Path = "/openai"
			q, err := url.ParseQuery(query)
			if err != nil {
				return "", batchFail(400, "invalid_request_error", "Invalid batch query")
			}
			if !q.Has("api-version") {
				q.Set("api-version", version)
			}
			query = q.Encode()
		}
	} else if !strings.HasSuffix(base.Path, "/v1") {
		base.Path = strings.TrimSuffix(base.Path, "/") + "/v1"
	}
	base.RawPath = ""
	base.Path += "/" + resource
	if id != "" {
		base.Path += "/" + id
	}
	if sub != "" {
		base.Path += "/" + sub
	}
	base.RawQuery = query
	return base.String(), nil
}

func (p batchProvider) authorize(req *http.Request) error {
	if p.secret == "" {
		if strings.EqualFold(p.kind, "azure") {
			return batchFail(502, "batch_upstream_unreachable", "Azure batch provider has no credential")
		}
		return nil
	}
	if !credentialTransportSecure(req.URL) {
		return batchFail(502, "batch_upstream_unreachable", "The batch provider requires HTTPS for credentials")
	}
	if strings.EqualFold(p.kind, "azure") {
		req.Header.Set("api-key", p.secret)
		return nil
	}
	name, format := strings.TrimSpace(p.auth), p.format
	if name == "" {
		name = "Authorization"
		if strings.EqualFold(p.kind, "anthropic") {
			name = "x-api-key"
		}
		if format == "" && name == "Authorization" {
			format = "Bearer {}"
		}
	}
	if format == "" {
		format = "{}"
	}
	req.Header.Set(name, strings.ReplaceAll(format, "{}", p.secret))
	return nil
}

func (g *Gateway) batchCall(ctx context.Context, p batchProvider, method, resource, id, sub, query string, data []byte, media string) (*http.Response, error) {
	return g.batchCallWithTimeout(ctx, p, method, resource, id, sub, query, data, media, 5*time.Minute)
}

func (g *Gateway) batchCallWithTimeout(ctx context.Context, p batchProvider, method, resource, id, sub, query string, data []byte, media string, timeout time.Duration) (*http.Response, error) {
	target, err := p.requestURL(resource, id, sub, query)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if media != "" {
		req.Header.Set("Content-Type", media)
	}
	if err = p.authorize(req); err != nil {
		return nil, err
	}
	client := g.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Timeout = timeout
	resp, err := client.Do(req)
	if err != nil {
		return nil, batchFail(502, "batch_upstream_unreachable", "Batch API upstream unreachable")
	}
	return resp, nil
}
func (g *Gateway) batchCapable(ctx context.Context, p batchProvider) bool {
	ttl := time.Duration(batchSetting("LOGOS_BATCH_CAPABILITY_TTL_HOURS", 24)) * time.Hour
	if p.capable.Valid && p.checked.Valid && time.Since(p.checked.Time) < ttl {
		return p.capable.Bool
	}
	resp, err := g.batchCall(ctx, p, "GET", "batches", "", "", "limit=1", nil, "")
	ok := false
	detail := "Batch capability probe failed"
	if err == nil {
		_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		resp.Body.Close()
		ok = resp.StatusCode >= 200 && resp.StatusCode < 300
		detail = "HTTP " + strconv.Itoa(resp.StatusCode)
	}
	_, _ = g.db.ExecContext(ctx, `INSERT INTO provider_batch_capability(provider_id,supports_batch,detail,checked_at)
 VALUES($1,$2,$3,now()) ON CONFLICT(provider_id) DO UPDATE SET supports_batch=excluded.supports_batch,detail=excluded.detail,checked_at=excluded.checked_at`, p.id, ok, detail)
	return ok
}
func readBatchResponse(resp *http.Response, limit int64) ([]byte, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, batchFail(502, "batch_upstream_unreachable", "Batch response exceeds the capture limit")
	}
	return body, nil
}
func (g *Gateway) batchContent(ctx context.Context, p batchProvider, id string) ([]byte, error) {
	return g.batchInputContent(ctx, p, id, false)
}

func (g *Gateway) batchInputContent(ctx context.Context, p batchProvider, id string, allowDeleted bool) ([]byte, error) {
	resp, err := g.batchCall(ctx, p, "GET", "files", id, "content", "", nil, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		if allowDeleted && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone) {
			return nil, nil
		}
		return nil, batchFail(502, "batch_upstream_unreachable", fmt.Sprintf("Batch provider could not read the input file (HTTP %d)", resp.StatusCode))
	}
	return readBatchResponse(resp, int64(batchSetting("LOGOS_MAX_BATCH_FILE_BYTES", 50<<20)))
}
