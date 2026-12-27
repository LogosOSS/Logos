//go:build !linux

package main

import (
	"net"
	"testing"
)

func TestTunnelUsesOriginalTCPReaderOnOtherPlatforms(t *testing.T) {
	conn := new(net.TCPConn)
	if tunnelReader(conn) != conn {
		t.Fatal("the portable tunnel must read directly from the original connection")
	}
}
