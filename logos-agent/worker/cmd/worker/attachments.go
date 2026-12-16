package main

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var attachmentPatterns = []*regexp.Regexp{
	regexp.MustCompile(`!\[[^\]]*\]\((https?://[^\s)]+)\)`),
	regexp.MustCompile(`(?i)<img[^>]+src=["'](https?://[^"']+)["']`),
	regexp.MustCompile(`https?://(?:user-images\.githubusercontent\.com|github\.com/user-attachments/assets)/[^\s"'<>)]+`),
}
var assetPath = regexp.MustCompile(`(?i)^/[^/]+/[^/]+/assets/`)

func githubHost(host string) bool {
	return host == "github.com" || host == "www.github.com" || host == "api.github.com"
}
func validAttachmentURL(u *url.URL) bool {
	if u == nil || u.User != nil || u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return strings.HasSuffix(host, ".githubusercontent.com") || githubHost(host) && (strings.HasPrefix(u.Path, "/user-attachments/assets/") || assetPath.MatchString(u.Path))
}
func attachmentURLs(text string) []string {
	type item struct {
		start int
		value string
	}
	var found []item
	for _, p := range attachmentPatterns {
		for _, idx := range p.FindAllStringSubmatchIndex(text, -1) {
			a, b := idx[0], idx[1]
			if len(idx) > 2 {
				a, b = idx[2], idx[3]
			}
			v := strings.TrimRight(text[a:b], ".,)")
			u, err := url.Parse(v)
			if err == nil && validAttachmentURL(u) {
				found = append(found, item{idx[0], v})
			}
		}
	}
	slices.SortFunc(found, func(a, b item) int { return a.start - b.start })
	out := []string{}
	for _, i := range found {
		if !slices.Contains(out, i.value) {
			out = append(out, i.value)
		}
		if len(out) == 5 {
			break
		}
	}
	return out
}

// Special-use ranges, including documentation, shared space and transition
// networks that can still satisfy IsGlobalUnicast (RFC 6890).
//
//go:embed special_use.cidr
var specialUseCIDRs string

var specialUse = func() []netip.Prefix {
	var ranges []netip.Prefix
	for _, cidr := range strings.Fields(specialUseCIDRs) {
		ranges = append(ranges, netip.MustParsePrefix(cidr))
	}
	return ranges
}()

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.Zone() != "" {
		return false
	}
	for _, prefix := range specialUse {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
func publicHost(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	name := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(name); err == nil {
		return publicAddress(ip)
	}
	return strings.Contains(name, ".") && !strings.HasSuffix(name, ".local") && !strings.HasSuffix(name, ".localhost")
}
func attachmentHTTP() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		var dialer net.Dialer
		for _, ip := range addresses {
			if publicAddress(ip) {
				if c, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port)); err == nil {
					return c, nil
				}
			}
		}
		return nil, fmt.Errorf("no reachable public address for attachment")
	}
	return &http.Client{Transport: tr, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func fetchImage(ctx context.Context, client *http.Client, raw string) ([]byte, string) {
	u, err := url.Parse(raw)
	if err != nil || !validAttachmentURL(u) {
		return nil, ""
	}
	for range 5 {
		req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
		if err != nil {
			return nil, ""
		}
		if githubHost(strings.ToLower(u.Hostname())) {
			if token := os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"); token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, ""
		}
		switch res.StatusCode {
		case 301, 302, 303, 307, 308:
			next, err := res.Location()
			res.Body.Close()
			if err != nil || !publicHost(next) {
				return nil, ""
			}
			u = next
		case 200:
			kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
			ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif"}[kind]
			if ext == "" {
				res.Body.Close()
				return nil, ""
			}
			const limit = 8 << 20
			b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
			res.Body.Close()
			if err != nil || len(b) > limit {
				return nil, ""
			}
			return b, ext
		default:
			res.Body.Close()
			return nil, ""
		}
	}
	return nil, ""
}
func (s *sessionManager) attachments(ctx context.Context, j jobFiles, task string) []string {
	urls := attachmentURLs(task)
	if len(urls) == 0 {
		return nil
	}
	client := attachmentHTTP()
	defer client.CloseIdleConnections()
	var paths []string
	for i, raw := range urls {
		b, ext := fetchImage(ctx, client, raw)
		if ext == "" {
			continue
		}
		uid := envInt("LOGOS_AGENT_SESSION_UID", 10001)
		dir, err := ensureRealDir(j.artDir, "attachments", uid)
		if err != nil {
			continue
		}
		name := fmt.Sprintf("%02d%s", i+1, ext)
		if err = writeAtomic(filepath.Join(dir, name), b, 0644); err == nil {
			paths = append(paths, "/artifacts/attachments/"+name)
		}
	}
	return paths
}
