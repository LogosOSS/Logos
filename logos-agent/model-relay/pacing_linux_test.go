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
func TestSocketReaderRetainsQueuedDataAcrossDeadlines(t *testing.T) {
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
	// No pending reader can take the handoff, so exercise the direct
	// fallback, including poller re-entry after EAGAIN on an empty pipe.
	r := &socketReader{raw: raw}
	r.attempt = r.tryRead
	if _, err := io.WriteString(writer, "one"); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 16)
	if n, err := r.Read(data); err != nil || string(data[:n]) != "one" {
		t.Fatalf("queued: %d bytes, %v", n, err)
	}
	if err := source.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Read(data); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("empty: %d bytes, %v", n, err)
	}
	if _, err := io.WriteString(writer, "late"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Read(data); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expired: %d bytes, %v", n, err)
	}
	if err := source.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Read(data); err != nil || string(data[:n]) != "late" {
		t.Fatalf("renewed: %d bytes, %v", n, err)
	}
	if n, err := r.Read(data); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("closed: %d bytes, %v", n, err)
	}
}
