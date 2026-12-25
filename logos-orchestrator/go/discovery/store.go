package discovery

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
)

func providers(ctx context.Context, db *sql.DB, azure bool) ([]provider, error) {
	rows, e := db.QueryContext(ctx, `SELECT id,base_url,coalesce(api_key,''),coalesce(auth_name,''),coalesce(auth_format,''),coalesce(cloud_provider_type::text,'')
 FROM providers WHERE provider_type='cloud' AND coalesce(base_url,'')<>'' AND (coalesce(cloud_provider_type::text,'')='azure')=$1 ORDER BY id`, azure)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []provider
	for rows.Next() {
		var p provider
		if e := rows.Scan(&p.ID, &p.URL, &p.Key, &p.Header, &p.Format, &p.Kind); e != nil {
			return nil, e
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
func knownBatch(ctx context.Context, db *sql.Tx, id int64) (map[string]bool, error) {
	rows, e := db.QueryContext(ctx, `SELECT batch_deployment,batch_deployment_ids FROM provider_model_batch_eligibility WHERE provider_id=$1 AND eligible`, id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	result := map[string]bool{}
	for rows.Next() {
		var first sql.NullString
		var raw []byte
		if e := rows.Scan(&first, &raw); e != nil {
			return nil, e
		}
		if first.Valid {
			result[first.String] = true
		}
		var ids []string
		if len(raw) > 0 {
			if e := json.Unmarshal(raw, &ids); e != nil {
				return nil, e
			}
		}
		for _, id := range ids {
			result[id] = true
		}
	}
	return result, rows.Err()
}
func checkProvider(ctx context.Context, tx *sql.Tx, p provider, lock bool) error {
	var current provider
	query := `SELECT id,base_url,coalesce(api_key,''),coalesce(auth_name,''),coalesce(auth_format,''),coalesce(cloud_provider_type::text,'')
 FROM providers WHERE id=$1 AND provider_type='cloud'`
	if lock {
		query += " FOR NO KEY UPDATE"
	}
	e := tx.QueryRowContext(ctx, query, p.ID).Scan(&current.ID, &current.URL, &current.Key, &current.Header, &current.Format, &current.Kind)
	if errors.Is(e, sql.ErrNoRows) {
		return errors.New("provider removed during discovery")
	}
	if e != nil {
		return e
	}
	// An operator may have edited the origin or rotated its credentials during the fetch.
	if current != p {
		return errors.New("provider changed during discovery")
	}
	return nil
}
func persist(ctx context.Context, tx *sql.Tx, p provider, c catalog) error {
	azure := p.Kind == "azure"
	if !azure && len(c.Models) == 0 {
		return nil
	}
	e := checkProvider(ctx, tx, p, true)
	if e != nil {
		return e
	}
	names := slices.Sorted(maps.Keys(c.Models))
	if names == nil {
		names = []string{}
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM model_provider mp USING models m WHERE mp.model_id=m.id AND mp.provider_id=$1 AND NOT(m.name=ANY($2::text[]))`, p.ID, pq.Array(names)); e != nil {
		return e
	}
	if !azure {
		if _, e = tx.ExecContext(ctx, `DELETE FROM cloud_model_context WHERE provider_id=$1`, p.ID); e != nil {
			return e
		}
	}
	for _, name := range names {
		m := c.Models[name]
		var id int64
		e = tx.QueryRowContext(ctx, `SELECT m.id FROM models m JOIN model_provider mp ON mp.model_id=m.id WHERE mp.provider_id=$1 AND m.name=$2 ORDER BY m.id LIMIT 1`, p.ID, name).Scan(&id)
		fresh := errors.Is(e, sql.ErrNoRows)
		if fresh {
			// Use the worker registry's per-name lock: the schema permits duplicate names.
			if _, e = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", name); e != nil {
				return e
			}
			e = tx.QueryRowContext(ctx, "SELECT id FROM models WHERE name=$1 ORDER BY id LIMIT 1", name).Scan(&id)
			if errors.Is(e, sql.ErrNoRows) {
				e = tx.QueryRowContext(ctx, `INSERT INTO models(name,weight_latency,weight_accuracy,weight_cost,weight_quality,tags,description) VALUES($1,0,0,0,0,'','') RETURNING id`, name).Scan(&id)
			}
		}
		if e != nil {
			return e
		}
		if azure {
			_, e = tx.ExecContext(ctx, `INSERT INTO model_provider(provider_id,model_id,endpoint,azure_synced_endpoint,azure_synced_provider_url) VALUES($1,$2,$3,$3,$4)
                ON CONFLICT(model_id,provider_id) DO UPDATE SET endpoint=excluded.endpoint,azure_synced_endpoint=excluded.azure_synced_endpoint,azure_synced_provider_url=excluded.azure_synced_provider_url
                WHERE (model_provider.endpoint,model_provider.azure_synced_endpoint,model_provider.azure_synced_provider_url) IS DISTINCT FROM (excluded.endpoint,excluded.azure_synced_endpoint,excluded.azure_synced_provider_url)`, p.ID, id, m.Endpoint, p.URL)
		} else if fresh {
			_, e = tx.ExecContext(ctx, `INSERT INTO model_provider(provider_id,model_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, p.ID, id)
		}
		if e != nil {
			return e
		}
		if fresh {
			if _, e = tx.ExecContext(ctx, `INSERT INTO model_discovery_notifications(model_id) VALUES($1) ON CONFLICT(model_id) DO UPDATE SET model_id=excluded.model_id`, id); e != nil {
				return e
			}
		}
		if !azure && (m.Min > 0 || m.Max > 0 || m.Overall > 0) {
			if _, e = tx.ExecContext(ctx, `INSERT INTO cloud_model_context(provider_id,model_name,context_current_min,context_current_max,context_overall,updated_at) VALUES($1,$2,nullif($3::int,0),nullif($4::int,0),nullif($5::int,0),now())`, p.ID, m.Name, m.Min, m.Max, m.Overall); e != nil {
				return e
			}
		}
	}
	if !azure {
		// Discovery confirms the default route for both new and existing links.
		// Operator-defined endpoints have not been verified by this listing.
		_, e = tx.ExecContext(ctx, `UPDATE model_provider mp
            SET cloud_synced_provider_url=$2, cloud_synced_model_name=m.name
            FROM models m
            WHERE mp.provider_id=$1 AND mp.model_id=m.id AND mp.endpoint IS NULL
              AND m.name=ANY($3::text[])
              AND (mp.cloud_synced_provider_url,mp.cloud_synced_model_name) IS DISTINCT FROM ($2,m.name)`,
			p.ID, p.URL, pq.Array(names))
		if e != nil {
			return e
		}
	}
	if c.Logos && p.Kind == "" {
		if _, e = tx.ExecContext(ctx, `UPDATE providers SET cloud_provider_type='logos' WHERE id=$1 AND cloud_provider_type IS NULL`, p.ID); e != nil {
			return e
		}
	}
	return nil
}
func (s *Service) notify(ctx context.Context) error {
	if s.web == "" || s.secret == "" {
		return nil
	}
	rows, e := s.db.QueryContext(ctx, "SELECT model_id,xmin::text FROM model_discovery_notifications ORDER BY model_id")
	if e != nil {
		return e
	}
	defer rows.Close()
	var ids []int64
	var versions []string
	for rows.Next() {
		var id int64
		var version string
		if e := rows.Scan(&id, &version); e != nil {
			return e
		}
		ids = append(ids, id)
		versions = append(versions, version)
	}
	if e = rows.Err(); e != nil || len(ids) == 0 {
		return e
	}
	rows.Close()

	payload, e := json.Marshal(map[string]any{"model_ids": ids})
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(s.web, "/")+"/internal/models_discovered", bytes.NewReader(payload))
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", "Bearer "+s.secret)
	req.Header.Set("Content-Type", "application/json")
	res, e := s.client.Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("discovery receipt HTTP %d", res.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	_, e = s.db.ExecContext(ctx, `DELETE FROM model_discovery_notifications n USING unnest($1::bigint[],$2::text[]) ack(id,version) WHERE n.model_id=ack.id AND n.xmin::text=ack.version`, pq.Array(ids), pq.Array(versions))
	return e
}
