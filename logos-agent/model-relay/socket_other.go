//go:build !linux

package main

import (
	"io"
	"net"
)

func tunnelReader(conn *net.TCPConn) io.Reader { return conn }

func bindBulkThread(net.Conn) func() { return nil }

func yieldBulkThread() {
	// Only the Linux forwarder binds a copy thread.
}
