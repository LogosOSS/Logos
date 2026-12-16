package main

import (
	"strings"
	"testing"
)

func TestFirewallRuleOrderChangesEvidence(t *testing.T) {
	fact := func(rules, groups []string) string {
		return secFingerprint(secMap{"hosts": []any{secMap{"firewall": secMap{"rules": rules}, "groups": groups}}})
	}
	groups := []string{"compute", "staging"}
	rules := []string{"deny fixture", "allow rest"}
	a := fact(rules, groups)
	if a == fact([]string{rules[1], rules[0]}, groups) {
		t.Fatal("ordered rule change was lost")
	}
	if a != fact(rules, []string{groups[1], groups[0]}) {
		t.Fatal("unordered group membership changed")
	}
}

func TestImageFingerprintPreservesRawFilesAndHostTargets(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	manifest := "registry.example/test@" + digest + " (distribution 1)"
	sbom := "/reports/" + digest + ".cdx.json (distribution 1)"
	hash := func(kind, target string) string {
		finding := secMap{"target": target}
		result := secFingerprint(secMap{"subjects": []any{secMap{"kind": kind, "key": digest, "findings": []any{finding}}}})
		if finding["target"] != target {
			t.Fatal("mutated task input")
		}
		return result
	}
	if hash("image", manifest) != hash("image", sbom) || hash("host", manifest) == hash("host", sbom) {
		t.Fatal("only image OS targets are interchangeable")
	}
	for _, other := range []string{"other.cdx.json (distribution 1)", "bin/app (distribution 1)", "bin/deps.json", "unknown"} {
		if hash("image", manifest) == hash("image", other) {
			t.Fatal(other)
		}
	}
}
