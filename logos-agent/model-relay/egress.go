package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	grantTTL             = 5 * time.Second
	connectTimeout       = 15 * time.Second
	tunnelTimeout        = 5 * time.Minute
	headerLimit          = 8192
	maxTunnelsPerSession = 64
)

var connectTarget = regexp.MustCompile(`^([A-Za-z0-9.-]{1,253}):([0-9]{1,5})$`)
var sessionUser = regexp.MustCompile(`^session-([0-9]{1,12})$`)

type egressGrant struct {
	Hosts        []string `json:"hosts"`
	Unrestricted bool     `json:"unrestricted"`
}

func (g *egressGrant) allows(host string) bool {
	if g == nil {
		return false
	}
	if g.Unrestricted {
		return true
	}
	host = strings.TrimRight(strings.ToLower(host), ".")
	for _, entry := range g.Hosts {
		pattern := strings.ToLower(strings.TrimSpace(entry))
		if strings.HasPrefix(pattern, "*.") {
			if strings.HasSuffix(host, pattern[1:]) {
				return true
			}
		} else if pattern != "" && pattern == host {
			return true
		}
	}
	return false
}

type cachedGrant struct {
	digest  [sha256.Size]byte
	expires time.Time
	ready   chan struct{}
	grant   *egressGrant
}

type egressProxy struct {
	socket      string
	lookup      func(context.Context, string, string) ([]netip.Addr, error)
	dial        func(context.Context, string, string) (net.Conn, error)
	ttl         time.Duration
	mu          sync.Mutex
	grants      map[int64]*cachedGrant
	open        map[int64]int
	lastCleanup time.Time
}

func newEgressProxy() (*egressProxy, error) {
	socket := os.Getenv("LOGOS_AGENT_EGRESS_GRANT_SOCKET")
	if socket == "" {
		return nil, errors.New("egress requires the worker grant socket")
	}
	dialer := &net.Dialer{Timeout: connectTimeout}
	return &egressProxy{
		socket: socket, lookup: net.DefaultResolver.LookupNetIP,
		dial: dialer.DialContext, ttl: grantTTL, grants: make(map[int64]*cachedGrant), open: make(map[int64]int),
	}, nil
}

func (p *egressProxy) fetchGrant(id int64, digest [sha256.Size]byte) *egressGrant {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var dial net.Dialer
	conn, err := dial.DialContext(ctx, "unix", p.socket)
	if err != nil {
		return nil
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return nil
	}
	if _, err := fmt.Fprintf(conn, "%d %x\n", id, digest); err != nil {
		return nil
	}
	// The runner returns one newline-delimited policy and never sends its Core credential.
	line, err := bufio.NewReaderSize(conn, 65536).ReadSlice('\n')
	var policy *egressGrant
	if err != nil || json.Unmarshal(line, &policy) != nil {
		return nil
	}
	return policy
}

func (p *egressProxy) grant(ctx context.Context, id int64, token string) *egressGrant {
	return p.sessionGrant(id, token).wait(ctx)
}

func (entry *cachedGrant) wait(ctx context.Context) *egressGrant {
	select {
	case <-entry.ready:
		return entry.grant
	case <-ctx.Done():
		return nil
	}
}

// One broker request serves all tunnels sharing a session and token. It has
// its own deadline so closing the first tunnel cannot cancel other waiters.
func (p *egressProxy) sessionGrant(id int64, token string) *cachedGrant {
	digest := sha256.Sum256([]byte(token))
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if now.Sub(p.lastCleanup) >= time.Minute {
		for sessionID, entry := range p.grants {
			if !now.Before(entry.expires) {
				delete(p.grants, sessionID)
			}
		}
		p.lastCleanup = now
	}
	if entry := p.grants[id]; entry != nil && entry.digest == digest && now.Before(entry.expires) {
		return entry
	}
	entry := &cachedGrant{digest: digest, expires: now.Add(p.ttl), ready: make(chan struct{})}
	p.grants[id] = entry
	go p.loadGrant(id, entry)
	return entry
}

func (p *egressProxy) loadGrant(id int64, entry *cachedGrant) {
	entry.grant = p.fetchGrant(id, entry.digest)
	if entry.grant == nil {
		p.mu.Lock()
		if p.grants[id] == entry {
			delete(p.grants, id)
		}
		p.mu.Unlock()
	}
	close(entry.ready)
}

func (p *egressProxy) reserve(id int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open[id] >= maxTunnelsPerSession {
		return false
	}
	p.open[id]++
	return true
}

func (p *egressProxy) release(id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open[id]--
	if p.open[id] == 0 {
		delete(p.open, id)
	}
}

func credentials(header string) (int64, string, bool) {
	scheme, value, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return 0, "", false
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil || !utf8.Valid(data) {
		return 0, "", false
	}
	user, token, ok := strings.Cut(string(data), ":")
	match := sessionUser.FindStringSubmatch(user)
	if !ok || match == nil || token == "" {
		return 0, "", false
	}
	id, err := strconv.ParseInt(match[1], 10, 64)
	return id, token, err == nil
}

func refuse(conn net.Conn, code int, reason string) {
	challenge := ""
	if code == 407 {
		challenge = "Proxy-Authenticate: Basic realm=\"logos-agent-session\"\r\n"
	}
	body := reason + "\n"
	fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\n%sContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		code, http.StatusText(code), challenge, len(body), body)
}

// Keep any bytes queued after CONNECT in the same buffered reader for the tunnel.
func readConnect(reader *bufio.Reader) (method, target, auth string, err error) {
	total := 0
	for {
		line, readErr := reader.ReadSlice('\n')
		total += len(line)
		if readErr != nil || total > headerLimit+4 || len(line) < 2 || line[len(line)-2] != '\r' {
			return "", "", "", errors.New("invalid or oversized CONNECT header")
		}
		if len(line) == 2 {
			return
		}
		if total == len(line) {
			var rest string
			method, rest, _ = strings.Cut(string(line[:len(line)-2]), " ")
			target, _, _ = strings.Cut(rest, " ")
		} else {
			name, value, ok := strings.Cut(string(line[:len(line)-2]), ":")
			if ok && strings.EqualFold(strings.TrimSpace(name), "Proxy-Authorization") {
				auth = strings.TrimSpace(value)
			}
		}
	}
}

func prefixes(values string) []netip.Prefix {
	var out []netip.Prefix
	for _, value := range strings.Fields(values) {
		out = append(out, netip.MustParsePrefix(value))
	}
	return out
}

// The IPv4 and IPv6 special-use ranges used by the worker's Python 3.13
// ipaddress.is_global policy. Go's IsGlobalUnicast alone includes private,
// shared, documentation and benchmarking ranges.
var nonPublic = prefixes(`
	0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24
	192.0.2.0/24 192.168.0.0/16 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 240.0.0.0/4
	64:ff9b:1::/48 100::/64 2001::/23 2001:db8::/32 2002::/16 3fff::/20 fc00::/7 fe80::/10
`)
var specialPublic = prefixes(`
	192.0.0.9/32 192.0.0.10/32 2001:1::1/128 2001:1::2/128 2001:3::/32
	2001:4:112::/48 2001:20::/28 2001:30::/28
`)

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.Zone() != "" {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(ip) {
			for _, exception := range specialPublic {
				if exception.Contains(ip) {
					return true
				}
			}
			return false
		}
	}
	return true
}

func (p *egressProxy) handle(conn net.Conn) {
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReaderSize(conn, headerLimit+4)
	method, target, auth, err := readConnect(reader)
	if err != nil {
		return
	}
	conn.SetReadDeadline(time.Time{})
	if !strings.EqualFold(method, "CONNECT") {
		refuse(conn, 405, "only HTTPS through CONNECT is allowed")
		return
	}
	match := connectTarget.FindStringSubmatch(target)
	if match == nil || strings.TrimLeft(match[2], "0") != "443" {
		refuse(conn, 403, "only port 443 is allowed")
		return
	}
	host := strings.ToLower(match[1])
	id, token, ok := credentials(auth)
	if !ok {
		refuse(conn, 407, "session credentials required")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	grant := p.grant(ctx, id, token)
	if grant == nil {
		refuse(conn, 407, "unknown or inactive session")
		return
	}
	if !grant.allows(host) {
		refuse(conn, 403, host+" is not an allowed host for this repository")
		return
	}
	if !p.reserve(id) {
		refuse(conn, 429, "too many open connections")
		return
	}
	defer p.release(id)
	lookupCtx, stopLookup := context.WithTimeout(ctx, connectTimeout)
	ips, err := p.lookup(lookupCtx, "ip", host)
	stopLookup()
	if err != nil || len(ips) == 0 {
		refuse(conn, 403, host+" does not resolve to a public address")
		return
	}
	// Validate the full answer before connecting to any of its literal addresses.
	for _, ip := range ips {
		if !publicAddress(ip) {
			refuse(conn, 403, host+" does not resolve to a public address")
			return
		}
	}
	var upstream net.Conn
	for _, ip := range ips {
		upstream, err = p.dial(ctx, "tcp", net.JoinHostPort(ip.Unmap().String(), "443"))
		if err == nil {
			break
		}
	}
	if err != nil {
		refuse(conn, 502, "could not connect to "+host)
		return
	}
	defer upstream.Close()
	policy := p.sessionGrant(id, token)
	if !policy.wait(ctx).allows(host) {
		refuse(conn, 403, "session egress grant withdrawn")
		return
	}
	conn.SetDeadline(time.Time{})
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	log.Printf("session %d connected to %s", id, host)
	done := make(chan struct{}, 2)
	go func() { copyTunnel(upstream, conn, reader); done <- struct{}{} }()
	go func() { copyTunnel(conn, upstream, upstream); done <- struct{}{} }()
	p.watchTunnel(id, token, host, policy, done)
}

// Renew at the actual expiry of each policy. A fixed per-tunnel ticker can
// reuse the same grant twice when a previous tick was processed late.
func (p *egressProxy) watchTunnel(id int64, token, host string, policy *cachedGrant, done <-chan struct{}) {
	timer := time.NewTimer(min(p.ttl, time.Until(policy.expires)))
	defer timer.Stop()
	var ready <-chan struct{}
	for finished := 0; finished < 2; {
		select {
		case <-done:
			finished++
		case <-timer.C:
			// Remain interruptible while the broker answers, even if the
			// other half of the connection finishes during renewal.
			policy = p.sessionGrant(id, token)
			ready = policy.ready
		case <-ready:
			if !policy.grant.allows(host) {
				log.Printf("session %d lost its grant for %s", id, host)
				return
			}
			ready = nil
			timer.Reset(min(p.ttl, time.Until(policy.expires)))
		}
	}
}

func copyTunnel(dst, src net.Conn, reader io.Reader) {
	if closer, ok := dst.(interface{ CloseWrite() error }); ok {
		defer closer.CloseWrite()
	}
	forwardStream(dst, src, reader, tunnelTimeout)
}

func egressPort() string {
	if value := os.Getenv("LOGOS_AGENT_EGRESS_LISTEN_PORT"); value != "" {
		return value
	}
	return "3128"
}

func listenEgress(host, port string) (net.Listener, error) {
	network := "tcp"
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4() {
			network = "tcp4"
		} else {
			network = "tcp6"
		}
	}
	return net.Listen(network, net.JoinHostPort(host, port))
}

func serveEgress() error {
	proxy, err := newEgressProxy()
	if err != nil {
		return err
	}
	host := os.Getenv("LOGOS_AGENT_EGRESS_LISTEN_HOST")
	if host == "" {
		host = "0.0.0.0"
	}
	listener, err := listenEgress(host, egressPort())
	if err != nil {
		return err
	}
	defer listener.Close()
	log.Printf("egress proxy listening on %s", listener.Addr())
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go proxy.handle(conn)
	}
}
