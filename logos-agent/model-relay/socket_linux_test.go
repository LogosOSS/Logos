package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func TestBusyReadQueueFallsBackWithoutLosingDeadlineOrEOF(t *testing.T) {
	writer, src := tcpPair(t)
	r := tunnelReader(src.(*net.TCPConn)).(*socketReader)
	// Occupy the only spare position. A successful read must not wait for
	// this queue or displace its existing entry.
	busy := make(chan *socketReader, 1)
	busy <- nil
	r.pending = busy
	if err := src.SetReadDeadline(time.Now().Add(25 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Read(make([]byte, 1)); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("timeout returned %d, %v", n, err)
	}
	if err := src.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "tail"); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "tail" || len(busy) != 1 || <-busy != nil {
		t.Fatalf("fallback read %q, %v", got, err)
	}
}

func TestFullReadSkipsTheNextThreadHandoff(t *testing.T) {
	writer, src := tcpPair(t)
	r := tunnelReader(src.(*net.TCPConn)).(*socketReader)
	pending := make(chan *socketReader, 1)
	r.pending = pending
	dispatched := make(chan int, 1)
	go func() {
		count := 0
		for request := range pending {
			count++
			request.receive()
			request.done <- struct{}{}
		}
		dispatched <- count
	}()
	defer func() {
		close(pending)
		if got := <-dispatched; got != 2 {
			t.Errorf("expected a handoff for the first and larger buffers, got %d", got)
		}
	}()
	if err := src.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "abc"); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	for i, size := range []int{1, 1, 2} {
		buf := make([]byte, size)
		if n, err := r.Read(buf); err != nil || n != 1 || buf[0] != "abc"[i] {
			t.Fatalf("read %d returned %d bytes %q, %v", i, n, buf, err)
		}
	}
}

func TestBusyBulkThreadsFallBackWithoutLosingData(t *testing.T) {
	source, src := tcpPair(t)
	peer, dst := tcpPair(t)
	for range cap(bulkThreads) {
		release := bindBulkThread(dst)
		if release == nil {
			t.Fatal("missing thread slot")
		}
		defer release()
	}
	if release := bindBulkThread(dst); release != nil {
		release()
		t.Fatal("unbounded thread count")
	}
	checkBulkTransfer(t, source, src, peer, dst)
}

func TestBulkThreadReleasedAfterHalfClose(t *testing.T) {
	source, src := tcpPair(t)
	peer, dst := tcpPair(t)
	checkBulkTransfer(t, source, src, peer, dst)
	if len(bulkThreads) != 0 {
		t.Fatal("stream retained its thread after half-close")
	}
}

func checkBulkTransfer(t *testing.T, source, src, peer, dst net.Conn) {
	t.Helper()
	limit := time.Now().Add(5 * time.Second)
	source.SetDeadline(limit)
	peer.SetDeadline(limit)
	done := make(chan struct{})
	go func() { defer close(done); copyTunnel(dst, src, src) }()
	payload := bytes.Repeat([]byte{7, 18, 3}, 512<<10)
	sent := make(chan error, 1)
	go func() {
		_, err := source.Write(payload)
		if err == nil {
			err = source.(*net.TCPConn).CloseWrite()
		}
		sent <- err
	}()
	if got, err := io.ReadAll(peer); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("got %d of %d bytes: %v", len(got), len(payload), err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("half-close did not release stream")
	}
}

// A small socket send buffer keeps the writer blocked until the receiver
// starts reading. The next read must still get its full idle period.
func TestBulkThreadSurvivesWriteBackpressure(t *testing.T) {
	source, src := tcpPair(t)
	peer, dst := tcpPair(t)
	if err := dst.(*net.TCPConn).SetWriteBuffer(16 << 10); err != nil {
		t.Fatal(err)
	}
	if err := peer.(*net.TCPConn).SetReadBuffer(128 << 10); err != nil {
		t.Fatal(err)
	}
	const idle = 300 * time.Millisecond
	limit := time.Now().Add(8 * time.Second)
	source.SetDeadline(limit)
	peer.SetDeadline(limit)
	done := make(chan struct{})
	go func() { defer close(done); forwardStream(dst, src, src, idle) }()
	payload := bytes.Repeat([]byte{0x23, 0xba}, 2<<20)
	sent := make(chan error, 1)
	go func() { _, err := source.Write(payload); sent <- err }()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(peer, got[:64<<10]); err != nil {
		t.Fatal(err)
	}
	if len(bulkThreads) != 1 {
		t.Fatal("expected a direct TCP stream")
	}
	time.Sleep(2 * idle)
	if _, err := io.ReadFull(peer, got[64<<10:]); err != nil || !bytes.Equal(got, payload) {
		t.Fatal("payload lost during stall", err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if _, err := source.Write([]byte("next")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(peer, got[:4]); err != nil || string(got[:4]) != "next" {
		t.Fatal("read stopped after write stall", err)
	}
	select {
	case <-done:
	case <-time.After(5 * idle):
		t.Fatal("idle stream did not stop")
	}
	if len(bulkThreads) != 0 {
		t.Fatal("idle stream did not release its thread")
	}
}

// After a burst, a peer can send one final byte and wait for an answer.
// Neither the data nor the half-close can depend on another full segment.
func TestBulkThreadForwardsSingleByteBeforeHalfClose(t *testing.T) {
	writer, source := tcpPair(t)
	receiver, target := tcpPair(t)
	deadline := time.Now().Add(5 * time.Second)
	for _, c := range []net.Conn{writer, receiver} {
		if err := c.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		copyTunnel(target, source, source)
	}()
	block := bytes.Repeat([]byte{0x3b}, 16<<10)
	got := make([]byte, len(block))
	for _, part := range [][]byte{block, block, block, block, {0x12}, {0x34}} {
		if _, err := writer.Write(part); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(receiver, got[:len(part)]); err != nil || !bytes.Equal(got[:len(part)], part) {
			t.Fatalf("forwarding %d bytes: %v", len(part), err)
		}
	}
	if err := writer.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if n, err := receiver.Read(got); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("after half-close got %d bytes, %v", n, err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("half-close did not release stream")
	}
}
