package main

import (
	"errors"
	"io"
	"net"
	"os"
	"time"
)

// Forward control frames immediately. When an origin continuously produces TLS
// records, gather a bounded group before waking the downstream socket again.
func copyTCPStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) bool {
	source, ok := src.(*net.TCPConn)
	if !ok || reader != src {
		return false
	}
	target, ok := dst.(*net.TCPConn)
	if !ok {
		return false
	}
	const recordSize = 16 << 10
	var buffer [4 * recordSize]byte
	for {
		if err := source.SetReadDeadline(time.Now().Add(idleTimeout)); err != nil {
			return true
		}
		n, err := source.Read(buffer[:])
		if err == nil && n >= recordSize && n < len(buffer)/2 {
			// A short final record must be flushed even if the peer keeps its
			// connection open waiting for the next request.
			source.SetReadDeadline(time.Now().Add(min(idleTimeout, 150*time.Microsecond)))
			additional, readErr := io.ReadAtLeast(source, buffer[n:], len(buffer)/2-n)
			n += additional
			if !errors.Is(readErr, os.ErrDeadlineExceeded) {
				err = readErr
			}
		}
		if n > 0 {
			if _, writeErr := target.Write(buffer[:n]); writeErr != nil {
				return true
			}
		}
		if err != nil {
			return true
		}
	}
}
