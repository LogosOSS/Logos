package main

import (
	"bytes"
	"io"
	"net"
	"runtime"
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

func TestTunnelSharesATurnBetweenSmallWrites(t *testing.T) {
	var dst bytes.Buffer
	writer := tunnelWriter{dst: &dst, budget: 8}
	for _, tc := range []struct {
		data string
		want int
	}{{"abc", 3}, {"defgh", 8}, {"ij", 2}, {"klmnopq", 7}} {
		if err := writer.send([]byte(tc.data)); err != nil || writer.forwarded != tc.want {
			t.Fatalf("writing %q: forwarded=%d, error=%v", tc.data, writer.forwarded, err)
		}
	}
	if dst.String() != "abcdefghijklmnopq" {
		t.Fatalf("forwarded %q", dst.String())
	}
}

type incompleteWrite struct{ err error }

func (w incompleteWrite) Write([]byte) (int, error) { return 0, w.err }

func TestTunnelStopsOnWriteFailure(t *testing.T) {
	w := tunnelWriter{dst: incompleteWrite{io.ErrClosedPipe}, budget: tunnelReadSize}
	if err := w.send([]byte("sample")); err != io.ErrClosedPipe || w.forwarded != 0 {
		t.Fatal(w.forwarded, err)
	}
	w.dst = incompleteWrite{}
	if err := w.send([]byte("sample")); err != io.ErrShortWrite || w.forwarded != 0 {
		t.Fatal(w.forwarded, err)
	}
}
