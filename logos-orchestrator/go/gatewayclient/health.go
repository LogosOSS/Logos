package gatewayclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type ProviderHealth struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

func ReadHealth(origin, secret string) func(context.Context) ([]ProviderHealth, error) {
	u, e := url.Parse(origin)
	valid := e == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && secret != ""
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context) ([]ProviderHealth, error) {
		if !valid {
			return nil, errors.New("cloud health unavailable")
		}
		req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(origin, "/")+"/internal/cloud_health", nil)
		if e != nil {
			return nil, e
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		res, e := client.Do(req)
		if e != nil {
			return nil, e
		}
		defer res.Body.Close()
		var body struct{ Providers []ProviderHealth }
		if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&body) != nil || body.Providers == nil {
			return nil, errors.New("cloud health unavailable")
		}
		for _, p := range body.Providers {
			if p.Name == "" || p.State == "" {
				return nil, errors.New("invalid cloud health response")
			}
		}
		return body.Providers, nil
	}
}
