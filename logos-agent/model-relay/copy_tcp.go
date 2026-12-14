package main

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// The reader can collect the next TCP burst while the writer drains the
// previous one. An unbuffered handoff keeps at most one read ahead and
// guarantees the writer has finished with a buffer before we reuse it.
func readTunnel(src net.Conn, reader io.Reader, idleTimeout time.Duration, chunks chan<- []byte, stop <-chan struct{}) {
	defer close(chunks)
	var buffers [2][128 << 10]byte
	lastActivity := time.Now()
	if src.SetReadDeadline(lastActivity.Add(idleTimeout)) != nil {
		return
	}
	i := 0
	for {
		data := buffers[i][:]
		n, err := reader.Read(data)
		if n > 0 {
			select {
			case chunks <- data[:n]:
				// Timeouts and empty reads never transfer buffer ownership.
				i = 1 - i
				lastActivity = time.Now()
			case <-stop:
				return
			}
		}
		if err == nil {
			continue
		}
		deadline := lastActivity.Add(idleTimeout)
		if !errors.Is(err, os.ErrDeadlineExceeded) || time.Until(deadline) <= 0 || src.SetReadDeadline(deadline) != nil {
			return
		}
		// A failed write can race with renewal of the idle deadline.
		select {
		case <-stop:
			return
		default:
		}
	}
}

func forwardStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) {
	chunks := make(chan []byte)
	stop := make(chan struct{})
	var group sync.WaitGroup
	group.Go(func() { readTunnel(src, reader, idleTimeout, chunks, stop) })
	defer group.Wait()
	for data := range chunks {
		if n, err := dst.Write(data); err != nil || n != len(data) {
			close(stop)
			// Interrupt only this direction. The peer may still send its response.
			src.SetReadDeadline(time.Now())
			return
		}
	}
}
