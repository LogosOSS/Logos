package main

import "testing"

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
