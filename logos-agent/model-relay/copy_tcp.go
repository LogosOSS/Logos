package main

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"time"
)

type tunnelWriter struct {
	dst       io.Writer
	single    bool
	forwarded int
}

// On one processor, let other ready tunnels run before waking the peer
// and limit each write to 64 KiB. Larger allocations can drain full reads.
func (w *tunnelWriter) send(data []byte) error {
	for len(data) > 0 {
		chunk := data
		if w.single {
			chunk = data[:min(len(data), 64<<10)]
			runtime.Gosched()
		}
		n, err := w.dst.Write(chunk)
		if err != nil {
			return err
		}
		if n != len(chunk) {
			return io.ErrShortWrite
		}
		data = data[n:]
		if !w.single {
			w.forwarded += n
			if w.forwarded >= 512<<10 {
				runtime.Gosched()
				w.forwarded = 0
			}
		}
	}
	return nil
}

// Flush every read, including a partial final TLS record, without waiting for more input.
func forwardStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) {
	var buffer [128 << 10]byte
	writer := tunnelWriter{dst: dst, single: runtime.GOMAXPROCS(0) == 1}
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
