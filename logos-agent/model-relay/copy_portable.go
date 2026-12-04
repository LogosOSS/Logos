//go:build !linux || (!amd64 && !arm64)

package main

import (
	"io"
	"net"
	"time"
)

func copyTCPStream(net.Conn, net.Conn, io.Reader, time.Duration) bool {
	return false
}
