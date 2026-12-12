package gatewayclient

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ProviderSpend checks admission for one selected provider before a chargeable operation.
func ProviderSpend(ctx context.Context, client *http.Client, origin, secret string, id int64) int {
	base := strings.TrimRight(origin, "/")
	u, e := url.Parse(base)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" || secret == "" {
		return 503
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/internal/provider-spend/status"
	q := url.Values{}
	q.Set("provider_id", strconv.FormatInt(id, 10))
	u.RawQuery = q.Encode()
	ctx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	req, e := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if e != nil {
		return 503
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, e := client.Do(req)
	if e != nil {
		return 503
	}
	defer resp.Body.Close()
	if resp.StatusCode == 402 {
		return 402
	}
	if resp.StatusCode != 204 {
		return 503
	}
	return 204
}
