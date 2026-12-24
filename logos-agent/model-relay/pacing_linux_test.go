package main

import (
	"errors"
	"io"
	"os"
	"testing"
	"time"
)

// A nonblocking pipe provides deterministic readiness, EOF and deadline
// transitions without depending on TCP segmentation or a scheduler delay.
func TestPacingDrainsQueuedBytesBeforePausing(t *testing.T) {
	source, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	defer writer.Close()
	raw, err := source.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	fallback := &firstTunnelRead{data: "late"}
	r := &socketReader{raw: raw, afterPause: fallback}
	r.attempt = r.readOnce
	if _, err := io.WriteString(writer, "one"); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 16)
	if n, err := r.Read(data); err != nil || string(data[:n]) != "one" || fallback.size != 0 {
		t.Fatalf("queued: %d bytes, %v, fallback %d", n, err, fallback.size)
	}
	if n, err := r.Read(data); !errors.Is(err, io.EOF) || string(data[:n]) != "late" || fallback.size != len(data) {
		t.Fatalf("empty: %d bytes, %v, fallback %d", n, err, fallback.size)
	}
	fallback.size = 0
	if err := source.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Read(data); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) || fallback.size != 0 {
		t.Fatalf("expired: %d bytes, %v, fallback %d", n, err, fallback.size)
	}
	if err := source.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Read(data); n != 0 || !errors.Is(err, io.EOF) || fallback.size != 0 {
		t.Fatalf("closed: %d bytes, %v, fallback %d", n, err, fallback.size)
	}
}
