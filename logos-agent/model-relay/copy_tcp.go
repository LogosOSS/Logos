package main

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"time"
)

// Forward each read immediately. A continuously readable bulk transfer yields
// after 128 KiB so other tunnels can deliver data and HTTP/2 control frames.
func forwardStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) {
	var buffer [64 << 10]byte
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
			if forwarded >= 128<<10 {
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
