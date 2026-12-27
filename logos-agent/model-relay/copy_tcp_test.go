package main

import (
	"bytes"
	"io"
	"net"
	"os"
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

func TestConcurrentBulkTunnelsDrain(t *testing.T) {
	t.Run("one processor", func(t *testing.T) { checkBulkTunnels(t, 1) })
	t.Run("two processors", func(t *testing.T) { checkBulkTunnels(t, 2) })
}

func checkBulkTunnels(t *testing.T, processors int) {
	previous := runtime.GOMAXPROCS(processors)
	defer runtime.GOMAXPROCS(previous)
	const tunnels = 4
	payload := func(stream int) []byte {
		data := make([]byte, (512<<10)+37)
		for i := range data {
			data[i] = byte((i + stream) % 251)
		}
		return data
	}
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
			_, err := s.writer.Write(payload(i))
			s.writer.Close()
			written <- err
		}()
	}
	for i, s := range streams {
		got, err := io.ReadAll(s.reader)
		if err != nil || !bytes.Equal(got, payload(i)) {
			t.Fatalf("stream %d: read %d bytes, error %v", i, len(got), err)
		}
	}
	for range streams {
		if err := <-written; err != nil {
			t.Fatal(err)
		}
	}
}

type incompleteWrite struct {
	permitFirst bool
	net.Conn
	err error
}

func (w *incompleteWrite) Write(p []byte) (int, error) {
	if w.permitFirst {
		w.permitFirst = false
		return len(p), nil
	}
	return 0, w.err
}

func TestTunnelWriteFailureInterruptsReadAhead(t *testing.T) {
	for _, first := range []bool{false, true} {
		for _, failure := range []error{io.ErrClosedPipe, nil} {
			client, source := tcpPair(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				forwardStream(&incompleteWrite{err: failure, permitFirst: first}, source, source, time.Minute)
			}()
			if _, err := client.Write(make([]byte, 8192)); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("reader still running after failed write", failure)
			}
			if _, err := source.Write([]byte("response")); err != nil {
				t.Fatal(err)
			}
			client.SetReadDeadline(time.Now().Add(time.Second))
			reply := make([]byte, len("response"))
			if _, err := io.ReadFull(client, reply); err != nil || string(reply) != "response" {
				t.Fatal("reverse direction closed", err)
			}
		}
	}
}

type interruptedRead struct {
	first *byte
	step  int
}

func (r *interruptedRead) Read(b []byte) (int, error) {
	r.step++
	switch r.step {
	case 1:
		r.first = &b[0]
		return copy(b, "first"), nil
	case 2:
		return 0, os.ErrDeadlineExceeded
	case 3:
		return 0, nil
	case 4:
		return 0, os.ErrDeadlineExceeded
	default:
		if r.first == &b[0] {
			return 0, io.ErrUnexpectedEOF
		}
		return copy(b, "last"), io.EOF
	}
}

func TestReadAheadRetainsTheWritersBufferAcrossInterruptedReads(t *testing.T) {
	_, source := tcpPair(t)
	q := newTunnelQueue()
	go q.read(source, &interruptedRead{}, time.Minute, nil)
	var received []string
	for data := range q.ready {
		received = append(received, string(data))
	}
	if len(received) != 2 || received[0] != "first" || received[1] != "last" {
		t.Fatal(received)
	}
}

func TestQueuedTunnelWritesRecycleOnlyAfterBothBlocksDrain(t *testing.T) {
	for _, failure := range []bool{false, true} {
		q := newTunnelQueue()
		for _, value := range []string{"first", "second"} {
			b := <-q.free
			q.ready <- b[:copy(b, value)]
		}
		close(q.ready)
		if failure {
			if q.write(&incompleteWrite{err: io.ErrClosedPipe}) || len(q.free) != 0 {
				t.Fatal("failed write released a buffer")
			}
			continue
		}
		reader, writer := tcpPair(t)
		reader.SetReadDeadline(time.Now().Add(time.Second))
		if !q.write(writer) || len(q.free) != 2 {
			t.Fatal("did not release both buffers")
		}
		writer.Close()
		if got, err := io.ReadAll(reader); err != nil || string(got) != "firstsecond" {
			t.Fatalf("got %q, %v", got, err)
		}
		for range 2 {
			if b := <-q.free; len(b) != 128<<10 {
				t.Fatalf("short recycled buffer: %d", len(b))
			}
		}
	}
}

type firstTunnelRead struct {
	size int
	data string
}

func (r *firstTunnelRead) Read(b []byte) (int, error) {
	r.size = len(b)
	return copy(b, r.data), io.EOF
}

func TestTunnelFirstReadHandlesEOFWithAndWithoutData(t *testing.T) {
	for _, payload := range []string{"", "short reply"} {
		source, _ := tcpPair(t)
		sink, dst := tcpPair(t)
		r := &firstTunnelRead{data: payload}
		forwardStream(dst, source, r, time.Second)
		dst.Close()
		sink.SetReadDeadline(time.Now().Add(time.Second))
		got, err := io.ReadAll(sink)
		if err != nil || string(got) != payload || r.size > 4096 {
			t.Fatalf("first read %d bytes, reply %q, err %v", r.size, got, err)
		}
	}
}

type deadlineCounter struct {
	net.Conn
	updates int
}

func (c *deadlineCounter) SetReadDeadline(deadline time.Time) error {
	c.updates++
	return c.Conn.SetReadDeadline(deadline)
}

func TestSmallTunnelFramesShareOneIdleTimer(t *testing.T) {
	_, source := tcpPair(t)
	sink, target := tcpPair(t)
	reader := io.MultiReader(bytes.NewBufferString("one"), bytes.NewBufferString("two"), bytes.NewBufferString("three"))
	counted := &deadlineCounter{Conn: source}
	forwardStream(target, counted, reader, time.Minute)
	target.Close()
	sink.SetReadDeadline(time.Now().Add(time.Second))
	if got, err := io.ReadAll(sink); err != nil || string(got) != "onetwothree" || counted.updates != 1 {
		t.Fatalf("got %q, deadline updates %d, error %v", got, counted.updates, err)
	}
}

func TestBulkFragmentPacing(t *testing.T) {
	const record = 16 << 10
	const active = 40 * time.Microsecond
	tests := []struct {
		name  string
		n     int
		gap   time.Duration
		yield bool
	}{
		{"small control frame", 1, active, false},
		{"buffered data", record, time.Microsecond, false},
		{"active stream", record, active, true},
		{"already coalesced", 64 << 10, active, false},
		{"slow peer", record, 2 * time.Millisecond, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldYieldBulkThread(tc.n, tc.gap); got != tc.yield {
				t.Fatalf("yield = %t, want %t", got, tc.yield)
			}
		})
	}
}

func TestBulkPacingAccountsForTLSFraming(t *testing.T) {
	const payload = 16 << 10
	const header = 5
	const overhead = 1 + 16
	record := payload + header + overhead
	const gap = 40 * time.Microsecond
	if !shouldYieldBulkThread(2*record, gap) {
		t.Fatal("two full TLS records escaped pacing because of record headers and tags")
	}
	for _, n := range []int{record * 3, record * 4, header} {
		if shouldYieldBulkThread(n, gap) {
			t.Fatalf("unnecessary delay after %d bytes", n)
		}
	}
	for _, d := range []time.Duration{time.Microsecond, 2 * time.Millisecond} {
		if shouldYieldBulkThread(2*record, d) {
			t.Fatalf("unexpected pause for gap %v", d)
		}
	}
}
