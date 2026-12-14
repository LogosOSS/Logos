package main

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"time"
)

// Flush short reads immediately. Let bulk responses drain multiple TLS
// records per syscall, then give other tunnels a turn after half a MiB.
func forwardStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) {
	var buffer [128 << 10]byte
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
			if forwarded >= 512<<10 {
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
