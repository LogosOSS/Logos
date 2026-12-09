package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"github.com/lib/pq"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

func secPortNumber(v any) (any, error) {
	n, err := secID(v)
	if err != nil || n.(int64) > 65535 {
		return nil, fmt.Errorf("port must be 1 to 65535")
	}
	return json.Number(strconv.FormatInt(n.(int64), 10)), nil
}
func secAddress(v any) (any, error) {
	if v == "" {
		return nil, nil
	}
	a, e := netip.ParseAddr(secString(v))
	if e != nil {
		return nil, e
	}
	return a.String(), nil
}
func secCIDR(v any) (any, error) {
	s := secString(v)
	if s == "any" {
		return s, nil
	}
	if p, e := netip.ParsePrefix(s); e == nil {
		return p.Masked().String(), nil
	}
	a, e := netip.ParseAddr(s)
	if e != nil {
		return nil, e
	}
	return netip.PrefixFrom(a, a.BitLen()).String(), nil
}
func secRange(v any) (any, error) {
	s := secString(v)
	parts := strings.Split(s, ":")
	if len(parts) > 2 {
		return nil, fmt.Errorf("invalid port range")
	}
	low := 0
	for _, p := range parts {
		if len(p) < 1 || len(p) > 5 || strings.Trim(p, "0123456789") != "" {
			return nil, fmt.Errorf("invalid port range")
		}
		n, e := strconv.Atoi(p)
		if e != nil || n < 1 || n > 65535 || n < low {
			return nil, fmt.Errorf("invalid port range")
		}
		low = n
	}
	return s, nil
}

var secPort = secObject(true, reqField("container_port", secPortNumber), optField("protocol", secText(1, 4, "tcp", "udp", "sctp"), "tcp"), optField("host_ip", secAddress, nil), reqField("host_port", secPortNumber))
var secFirewallRule = secObject(true, optField("direction", secText(1, 5, "in", "route"), "in"), optField("destination", secCIDR, "any"), reqField("action", secText(1, 6, "allow", "deny", "reject", "limit")), optField("protocol", secText(1, 3, "tcp", "udp", "any"), "any"), optField("port", secRange, nil), optField("source", secCIDR, "any"))
var secFirewall = secObject(true, reqField("active", secBool), optField("default_routed", secText(1, 6, "allow", "deny", "reject"), nil), optField("default_incoming", secText(1, 6, "allow", "deny", "reject"), nil), optField("filters_published_ports", secBool, nil), optField("rules", secArray(secFirewallRule, 0, 200), nil))

func secPortList(v any) (any, error) {
	raw, e := secArray(secPort, 0, 100)(v)
	if e != nil {
		return nil, e
	}
	ports := raw.([]any)
	order := func(a, b any) int {
		l, r := secObj(a), secObj(b)
		hp, _ := intArg(l["host_port"])
		hq, _ := intArg(r["host_port"])
		cp, _ := intArg(l["container_port"])
		cq, _ := intArg(r["container_port"])
		return cmp.Or(cmp.Compare(hp, hq), strings.Compare(secString(l["protocol"]), secString(r["protocol"])), cmp.Compare(cp, cq), strings.Compare(secString(l["host_ip"]), secString(r["host_ip"])))
	}
	slices.SortFunc(ports, order)
	return slices.CompactFunc(ports, func(a, b any) bool { return order(a, b) == 0 }), nil
}
func secNetworkList(v any) (any, error) {
	raw, e := secArray(secText(1, 200), 0, 20)(v)
	if e != nil {
		return nil, e
	}
	a := raw.([]any)
	slices.SortFunc(a, func(x, y any) int { return strings.Compare(secString(x), secString(y)) })
	return slices.Compact(a), nil
}
func secNullableJSON(v any) any {
	if v == nil {
		return nil
	}
	return secJSON(v)
}

type secNetworks struct {
	members map[[2]string][]string
	unknown map[string]int
}

func (s *secTransaction) peerNetworks(containers []secMap) secNetworks {
	hosts := map[string]bool{}
	for _, c := range containers {
		if len(secStrings(c["networks"])) > 0 {
			hosts[secString(c["key"])] = true
		}
	}
	p := secNetworks{map[[2]string][]string{}, map[string]int{}}
	if len(hosts) == 0 {
		return p
	}
	for _, r := range s.rows("SELECT host_key,name,networks FROM security_fleet_containers WHERE host_key=ANY(:hosts) ORDER BY host_key,name", secMap{"hosts": pq.Array(sortedSet(hosts))}) {
		host := secString(r["host_key"])
		if r["networks"] == nil {
			p.unknown[host]++
		}
		for _, n := range secStrings(r["networks"]) {
			key := [2]string{host, n}
			p.members[key] = append(p.members[key], secString(r["name"]))
		}
	}
	return p
}
func (p secNetworks) container(r secMap) secMap {
	c := secPick(r, "name", "image_ref", "compose_project", "compose_service")
	if v := r["published_ports"]; v != nil {
		c["published_ports"] = v
	}
	if r["networks"] == nil {
		return c
	}
	nets := []secMap{}
	host, name := secString(r["key"]), secString(r["name"])
	for _, n := range secStrings(r["networks"]) {
		info := secMap{"name": n}
		if n != "host" && n != "none" {
			peers := []string{}
			for _, p := range p.members[[2]string{host, n}] {
				if p != name {
					peers = append(peers, p)
				}
			}
			info["peers"] = peers[:min(len(peers), 20)]
			if len(peers) > 20 {
				info["more_peers"] = len(peers) - 20
			}
			if cnt := p.unknown[host]; cnt > 0 {
				info["unknown_peers"] = cnt
			}
		}
		nets = append(nets, info)
	}
	c["networks"] = nets
	return c
}
