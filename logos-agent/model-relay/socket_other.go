//go:build !linux

package main

import (
	"io"
	"net"
)

func tunnelReader(conn *net.TCPConn) io.Reader { return conn }

func bindBulkThread(net.Conn) func() { return nil }

func pacedTunnelReader(*net.TCPConn) io.Reader { return nil }
