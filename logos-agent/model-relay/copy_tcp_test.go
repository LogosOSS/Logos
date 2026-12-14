package main

import (
	"bytes"
	"io"
	"net"
	"runtime"
	"slices"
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
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardStream(target, source, source, timeout)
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
	case <-done:
	case <-time.After(3 * timeout):
		t.Fatal("idle stream did not time out")
	}
}

func TestPartialTLSRecordBatchIsFlushedWithoutAnotherWrite(t *testing.T) {
	writer, source := tcpPair(t)
	reader, target := tcpPair(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardStream(target, source, source, time.Minute)
	}()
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

func TestEgressSchedulingRespectsExplicitAndLargerAllocations(t *testing.T) {
	previous := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(previous)
	for _, tc := range []struct {
		available int
		override  string
		want      int
	}{{1, "", 1}, {2, "", 1}, {2, "2", 2}, {4, "", 4}} {
		t.Setenv("GOMAXPROCS", tc.override)
		runtime.GOMAXPROCS(tc.available)
		configureEgressScheduler()
		if got := runtime.GOMAXPROCS(0); got != tc.want {
			t.Fatalf("available=%d override=%q: got %d, want %d", tc.available, tc.override, got, tc.want)
		}
	}
}

func TestConcurrentBulkTunnelsDrainOnOneProcessor(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	const tunnels = 4
	const payloadSize = (512 << 10) + 37
	type stream struct{ writer, reader net.Conn }
	var streams [tunnels]stream
	for i := range streams {
		writer, source := tcpPair(t)
		reader, target := tcpPair(t)
		streams[i] = stream{writer, reader}
		reader.SetReadDeadline(time.Now().Add(5 * time.Second))
		go copyTunnel(target, source, source)
	}
	written := make(chan error, tunnels)
	for i, s := range streams {
		go func() {
			_, err := s.writer.Write(bytes.Repeat([]byte{byte(i)}, payloadSize))
			s.writer.Close()
			written <- err
		}()
	}
	for i, s := range streams {
		got, err := io.ReadAll(s.reader)
		if err != nil || !bytes.Equal(got, bytes.Repeat([]byte{byte(i)}, payloadSize)) {
			t.Fatalf("stream %d: read %d bytes, error %v", i, len(got), err)
		}
	}
	for range streams {
		if err := <-written; err != nil {
			t.Fatal(err)
		}
	}
}

type batchWriter struct {
	bytes.Buffer
	writes []int
	failAt int
}

func (w *batchWriter) Write(b []byte) (int, error) {
	w.writes = append(w.writes, len(b))
	switch w.failAt {
	case len(w.writes):
		return 0, io.ErrClosedPipe
	case -1:
		return 0, nil
	}
	return w.Buffer.Write(b)
}

func TestTunnelBatchWritesTheTailAndStopsOnFailure(t *testing.T) {
	payload := append(bytes.Repeat([]byte{1}, 64<<10), []byte("tail")...)
	var dst batchWriter
	writer := tunnelWriter{dst: &dst, single: true}
	if err := writer.send(payload); err != nil || !bytes.Equal(dst.Bytes(), payload) || !slices.Equal(dst.writes, []int{64 << 10, 4}) {
		t.Fatal(dst.writes, err)
	}
	dst = batchWriter{}
	parallel := tunnelWriter{dst: &dst}
	if err := parallel.send(payload); err != nil || !slices.Equal(dst.writes, []int{len(payload)}) {
		t.Fatal(dst.writes, err)
	}
	dst = batchWriter{failAt: 1}
	if err := writer.send(payload); err != io.ErrClosedPipe || len(dst.writes) != 1 {
		t.Fatal(dst.writes, err)
	}
	dst = batchWriter{failAt: -1}
	if err := writer.send(payload); err != io.ErrShortWrite || len(dst.writes) != 1 {
		t.Fatal(dst.writes, err)
	}
}
