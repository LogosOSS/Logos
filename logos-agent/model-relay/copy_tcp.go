package main

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"time"
)

const tunnelReadSize = 128 << 10

type tunnelWriter struct {
	dst       io.Writer
	budget    int
	forwarded int
}

// Keep each socket read intact. Short control messages can share a turn,
// but a busy tunnel yields before its next write would exceed the budget.
func (w *tunnelWriter) send(data []byte) error {
	if w.forwarded+len(data) > w.budget {
		runtime.Gosched()
		w.forwarded = 0
	}
	n, err := w.dst.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	w.forwarded += n
	return nil
}

// Flush every read, including a partial final TLS record, without waiting for more input.
func forwardStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) {
	var buffer [tunnelReadSize]byte
	writer := tunnelWriter{dst: dst, budget: 4 * tunnelReadSize}
	if runtime.GOMAXPROCS(0) == 1 {
		writer.budget = tunnelReadSize
	}
	lastActivity := time.Now()
	if err := src.SetReadDeadline(lastActivity.Add(idleTimeout)); err != nil {
		return
	}
	for {
		n, readErr := reader.Read(buffer[:])
		if n > 0 {
			if writer.send(buffer[:n]) != nil {
				return
			}
			lastActivity = time.Now()
		}
		if readErr != nil {
			deadline := lastActivity.Add(idleTimeout)
			if errors.Is(readErr, os.ErrDeadlineExceeded) && time.Until(deadline) > 0 && src.SetReadDeadline(deadline) == nil {
				continue
			}
			return
		}
	}
}
