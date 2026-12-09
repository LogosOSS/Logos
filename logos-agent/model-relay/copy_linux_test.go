//go:build linux && (amd64 || arm64)

package main

import (
	"io"
	"net"
	"testing"
	"time"
)

func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dialed, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dialed.Close() })
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { accepted.Close() })
	return dialed, accepted
}

func TestSpliceTimesOutOnlyAfterAnIdlePeriod(t *testing.T) {
	const timeout = 300 * time.Millisecond
	writer, source := tcpPair(t)
	reader, target := tcpPair(t)
	reader.SetDeadline(time.Now().Add(4 * time.Second))
	done := make(chan bool, 1)
	go func() {
		done <- copyTCPStream(target, source, source, timeout)
	}()
	start := time.Now()
	for time.Since(start) < 2*timeout {
		if _, err := writer.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 1)
		if _, err := io.ReadFull(reader, buf); err != nil || buf[0] != 'x' {
			t.Fatalf("active stream interrupted: %q, %v", buf, err)
		}
		time.Sleep(timeout / 8)
	}
	select {
	case handled := <-done:
		if !handled {
			t.Fatal("Linux fast path was not used")
		}
	case <-time.After(3 * timeout):
		t.Fatal("idle stream did not time out")
	}
}
