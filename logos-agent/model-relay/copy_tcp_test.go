package main

import (
	"bytes"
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

func TestTCPForwarderTimesOutOnlyAfterAnIdlePeriod(t *testing.T) {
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
			t.Fatal("TCP stream was not handled")
		}
	case <-time.After(3 * timeout):
		t.Fatal("idle stream did not time out")
	}
}

func TestPartialTLSRecordBatchIsFlushedWithoutAnotherWrite(t *testing.T) {
	writer, source := tcpPair(t)
	reader, target := tcpPair(t)
	done := make(chan bool, 1)
	go func() { done <- copyTCPStream(target, source, source, time.Minute) }()
	payload := bytes.Repeat([]byte{0xae}, 18<<10)
	if _, err := writer.Write(payload); err != nil {
		t.Fatal(err)
	}
	reader.SetReadDeadline(time.Now().Add(time.Second))
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(reader, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatal("partial record was not flushed", err)
	}
	writer.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("origin closure did not stop the copy")
	}
}
