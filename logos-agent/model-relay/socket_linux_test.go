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
