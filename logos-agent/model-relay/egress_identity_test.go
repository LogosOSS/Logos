package main

import (
	"encoding/base64"
	"testing"
)

func TestEgressRequiresRunnerSocket(t *testing.T) {
	t.Setenv("LOGOS_AGENT_EGRESS_GRANT_SOCKET", "")
	if p, err := newEgressProxy(); err == nil || p != nil {
		t.Fatal("proxy initialized without the runner socket")
	}
}

func TestProxySessionCredentials(t *testing.T) {
	for _, tc := range []struct {
		user  string
		id    int64
		valid bool
	}{
		{"session-7", 7, true}, {"session-0007", 7, true}, {"session-999999999999", 999999999999, true},
		{"session-1000000000000", 0, false}, {"session-", 0, false}, {"session-7.0", 0, false}, {"session-7e0", 0, false},
		{"session--1", 0, false}, {"other-7", 0, false},
	} {
		part := base64.StdEncoding.EncodeToString([]byte(tc.user + ":token:part"))
		id, token, valid := credentials("Basic " + part)
		if valid != tc.valid || valid && (id != tc.id || token != "token:part") {
			t.Errorf("unexpected parsing of %q", tc.user)
		}
	}
}
