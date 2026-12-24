package main

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// Each direction owns two buffers. A buffer is either free, being read,
// queued for the writer or still in use by the socket write.
type tunnelQueue struct {
	free, ready chan []byte
	lastWrite   time.Time
}

func newTunnelQueue() tunnelQueue {
	q := tunnelQueue{free: make(chan []byte, 2), ready: make(chan []byte, 2)}
	for range cap(q.free) {
		q.free <- make([]byte, 128<<10)
	}
	return q
}

// A busy tunnel only needs a new timer when the previous deadline fires.
// Keep the expiry relative to the last activity, even after an early timeout.
func renewTunnelDeadline(src net.Conn, lastActivity time.Time, idleTimeout time.Duration, err error) bool {
	deadline := lastActivity.Add(idleTimeout)
	return errors.Is(err, os.ErrDeadlineExceeded) && time.Until(deadline) > 0 && src.SetReadDeadline(deadline) == nil
}

// A timed-out read owns one buffer. Once it also holds the other,
// all earlier writes have drained and the writer cannot update lastWrite.
// A blocked write must not consume the next read's idle period.
func (q *tunnelQueue) drainedAt(stop <-chan struct{}) time.Time {
	select {
	case b := <-q.free:
		at := q.lastWrite
		q.free <- b
		return at
	case <-stop:
		return time.Time{}
	}
}

func (q *tunnelQueue) read(src net.Conn, reader io.Reader, idleTimeout time.Duration, stop <-chan struct{}) {
	defer close(q.ready)
	lastActivity := time.Now()
	if src.SetReadDeadline(lastActivity.Add(idleTimeout)) != nil {
		return
	}
	var data []byte
	for {
		if data == nil {
			select {
			case data = <-q.free:
			case <-stop:
				return
			}
		}
		n, err := reader.Read(data)
		if n > 0 {
			// Taking a free buffer guarantees space in ready, even on shutdown.
			q.ready <- data[:n]
			data = nil
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return
		}
		if n > 0 {
			lastActivity = time.Now()
		} else if time.Until(lastActivity.Add(idleTimeout)) <= 0 {
			lastActivity = q.drainedAt(stop)
		}
		if !renewTunnelDeadline(src, lastActivity, idleTimeout, err) {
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

// Combine two reads in one TCP writev when both are already queued.
// Never wait for more bytes before sending a partial TLS record.
func (q *tunnelQueue) write(dst net.Conn) bool {
	var pair [2][]byte
	var pending net.Buffers
	for first := range q.ready {
		if len(q.ready) == 0 {
			if n, err := dst.Write(first); err != nil || n != len(first) {
				return false
			}
			q.lastWrite = time.Now()
			q.free <- first[:cap(first)]
			continue
		}
		second := <-q.ready
		pair[0], pair[1] = first, second
		pending = pair[:]
		if n, err := pending.WriteTo(dst); err != nil || n != int64(len(first)+len(second)) {
			return false
		}
		q.lastWrite = time.Now()
		q.free <- first[:cap(first)]
		q.free <- second[:cap(second)]
	}
	return true
}

// When the socket is draining a backlog, take the next read immediately.
// When individual TLS-sized chunks arrive a few tens of microseconds apart,
// one scheduling interval can let TCP combine several into the next read.
// Keep tiny control frames, large reads and slow peers on the direct path.
func shouldYieldBulkThread(n int, gap time.Duration) bool {
	// Even two ordinary 16 KiB TLS records exceed 32 KiB on the wire.
	// Allow for the five-byte header and up to 2 KiB of expansion per record.
	const maxRecord = (18 << 10) + 5
	return n >= 8<<10 && n <= 2*maxRecord && gap >= 16*time.Microsecond && gap <= time.Millisecond
}

func forwardStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) {
	// Small requests and control packets do not need a bulk queue. Switch
	// each direction independently once a read fills the initial buffer.
	small := 4096
	if b, ok := reader.(*bufio.Reader); ok {
		// Avoid splitting a pipelined upload across the initial write and
		// the bulk queue. If CONNECT left no bytes, read the socket directly.
		small = max(small, b.Buffered())
		if tcp, ok := src.(*net.TCPConn); ok && b.Buffered() == 0 {
			reader = tcp
		}
	}
	data := make([]byte, small)
	lastActivity := time.Now()
	if src.SetReadDeadline(lastActivity.Add(idleTimeout)) != nil {
		return
	}
	var paced io.Reader
	var paceNext bool
	for {
		current := reader
		if paceNext {
			current, paceNext = paced, false
		}
		n, readErr := current.Read(data)
		if n > 0 {
			if written, err := dst.Write(data[:n]); err != nil || written != n {
				return
			}
			now := time.Now()
			paceNext = paced != nil && shouldYieldBulkThread(n, now.Sub(lastActivity))
			lastActivity = now
		}
		if readErr != nil && !renewTunnelDeadline(src, lastActivity, idleTimeout, readErr) {
			return
		}
		// Drain CONNECT read-ahead before using the socket directly.
		// Keep small control packets off the bulk read queue.
		if b, ok := reader.(*bufio.Reader); ok && n > 0 && b.Buffered() == 0 {
			if tcp, ok := src.(*net.TCPConn); ok {
				reader = tcp
			}
		}
		if n != small || len(data) != small {
			continue
		}
		if tcp, ok := reader.(*net.TCPConn); ok {
			if release := bindBulkThread(dst); release != nil {
				defer release()
				paced = pacedTunnelReader(tcp)
				data = make([]byte, 128<<10)
				continue
			}
			reader = tunnelReader(tcp)
		}
		forwardQueued(dst, src, reader, idleTimeout)
		return
	}
}

func forwardQueued(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) {
	q := newTunnelQueue()
	stop := make(chan struct{})
	var group sync.WaitGroup
	group.Go(func() { q.read(src, reader, idleTimeout, stop) })
	if !q.write(dst) {
		close(stop)
		// Interrupt only this direction. The peer may still send its response.
		src.SetReadDeadline(time.Now())
	}
	group.Wait()
}
