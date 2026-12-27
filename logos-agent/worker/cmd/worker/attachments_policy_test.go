package main

import (
	"net/netip"
	"testing"
)

func TestAttachmentSpecialUseBoundaries(t *testing.T) {
	for _, raw := range []string{"100.64.0.0", "100.127.255.255", "::ffff:192.0.2.1", "198.19.255.255", "203.0.113.1", "2001:db8::1", "64:ff9b::1", "2002::1", "::ffff:127.0.0.1"} {
		if publicAddress(netip.MustParseAddr(raw)) {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{"100.63.255.255", "100.128.0.0", "198.20.0.0"} {
		if !publicAddress(netip.MustParseAddr(raw)) {
			t.Errorf("blocked %s", raw)
		}
	}
}
