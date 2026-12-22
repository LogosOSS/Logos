package main

import (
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
