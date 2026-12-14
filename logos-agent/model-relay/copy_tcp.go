package main

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"time"
)

// Write each read immediately. A single run queue needs more frequent
// scheduling points so that a busy socket cannot delay other tunnels.
func forwardStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) {
	var buffer [128 << 10]byte
	yieldAfter := 512 << 10
	if runtime.GOMAXPROCS(0) == 1 {
		yieldAfter = 32 << 10
	}
	var forwarded int
	lastActivity := time.Now()
	if err := src.SetReadDeadline(lastActivity.Add(idleTimeout)); err != nil {
		return
	}
	for {
		n, readErr := reader.Read(buffer[:])
		if n > 0 {
			if _, err := dst.Write(buffer[:n]); err != nil {
				return
			}
			lastActivity = time.Now()
			forwarded += n
			if forwarded >= yieldAfter {
				runtime.Gosched()
				forwarded = 0
			}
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
