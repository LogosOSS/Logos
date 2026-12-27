package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestExposureValidationAndFirewallOrder(t *testing.T) {
	ports := []any{secMap{"container_port": json.Number("42"), "host_port": "8100", "host_ip": ""}, secMap{"container_port": "42", "host_port": "8100"}, secMap{"container_port": "90", "host_port": "20", "host_ip": "2001:0db8::1"}}
	p, e := secPortList(ports)
	if e != nil {
		t.Fatal(e)
	}
	ordered := secDocs(p)
	if len(ordered) != 2 || ordered[0]["host_ip"] != "2001:db8::1" || ordered[1]["host_ip"] != nil {
		t.Fatal(p)
	}
	for _, port := range []string{"0", "65536", "1:0", "4:2", "ip"} {
		if _, e := secRange(port); e == nil {
			t.Fatal(port)
		}
	}
	for _, ip := range []string{"bad", "192.0.2.3/33"} {
		if _, e := secCIDR(ip); e == nil {
			t.Fatal(ip)
		}
	}
	rules := []any{secMap{"action": "allow"}, secMap{"action": "deny"}}
	data := secMap{"firewall": secMap{"rules": rules}}
	before := secCanonical(data)
	slices.Reverse(rules)
	if before == secCanonical(data) {
		t.Fatal("firewall precedence changed without a fingerprint change")
	}
	data = secMap{"network_groups": secMap{"rules": rules}}
	before = secCanonical(data)
	slices.Reverse(rules)
	if before != secCanonical(data) {
		t.Fatal("unrelated lists became order sensitive")
	}
	peers := secNetworks{map[[2]string][]string{}, map[string]int{"h": 2}}
	for i := range 23 {
		peers.members[[2]string{"h", "mesh"}] = append(peers.members[[2]string{"h", "mesh"}], fmt.Sprintf("p%02d", i))
	}
	c := peers.container(secMap{"key": "h", "name": "p00", "networks": []any{"host", "mesh", "none"}})
	nets := c["networks"].([]secMap)
	if len(nets) != 3 || len(nets[0]) != 1 || len(nets[2]) != 1 || nets[1]["more_peers"] != 2 || nets[1]["unknown_peers"] != 2 {
		t.Fatal(nets)
	}
	if got := nets[1]["peers"].([]string); len(got) != 20 || slices.Contains(got, "p00") {
		t.Fatal(got)
	}
}
func TestStandingFactScopeAndBoundedTask(t *testing.T) {
	for ref, expected := range map[string]string{"library/postgres": "docker.io/library/postgres", "index.docker.io/postgres:17": "docker.io/library/postgres", "registry.example:5000/team/app:1": "registry.example:5000/team/app"} {
		if imageRepository(ref) != expected {
			t.Fatal(ref)
		}
	}
	for _, shape := range []secMap{{"compose_service": "db"}, {"image": "sha256:0123"}, {"group_value": "lab"}, {"group_name": "zone"}, {"host": 42}, {"image": "invalid repo"}} {
		shape["fact"] = strings.Repeat("x", 20)
		if _, e := secNote(shape); e == nil {
			t.Fatal(shape)
		}
	}
	note := secMap{"id": int64(3), "fact": "example", "image": "docker.io/library/postgres", "group_name": "domain", "group_value": "test"}
	host := secMap{"key": "h", "groups": secMap{"domain": "test"}, "containers": []secMap{{"image_ref": "postgres:17"}}}
	subjects := []secMap{{"kind": "host", "key": "h", "hosts": []secMap{host}, "findings": []secMap{}}, {"kind": "image", "key": "sha", "hosts": []secMap{host}, "findings": []secMap{}}}
	match := noteMatcher{[]secMap{note}, map[[3]string][]int64{}}
	if n := match.evidence(subjects[:1]); len(n) != 0 {
		t.Fatal(n)
	}
	if n := match.evidence(subjects[1:]); len(n) != 1 || len(secStrings(n[0]["hosts"])) != 1 {
		t.Fatal(n)
	}
	e := secMap{"subjects": subjects}
	all := []secMap{}
	for i := range 100 {
		all = append(all, secMap{"id": int64(i), "hosts": []string{"h"}, "scope": secMap{"host": "h"}, "fact": strings.Repeat("ä", 1000+i)})
	}
	e["notes"] = all
	c := secClaim{999999, e}
	shown := shownEvidence(nil, c)
	testTask := secBatchTask(nil, []secClaim{{c.id, shown}})
	if len(testTask) > fleetTaskLimit || shown["omitted_notes"] == nil || len(evidenceNotes(e)) != 100 || len(evidenceNotes(shown)) == 0 || !strings.Contains(testTask, "ä") || strings.Contains(testTask, `\u00e4`) {
		t.Fatal(len(testTask), shown["omitted_notes"])
	}
}
