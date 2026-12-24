package main

import (
	"io"
	"net"
	"runtime"
	"sync"
	"syscall"
	"time"
)

// A short read can leave many small segments to forward separately. Hand
// the next nonblocking attempt to one shared thread so TCP can coalesce
// incoming data. A busy queue falls back to the caller. Only the caller
// waits for socket readiness.
var tunnelReads = sync.OnceValue(func() chan *socketReader {
	pending := make(chan *socketReader, 2)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for r := range pending {
			r.receive()
			r.done <- struct{}{}
		}
	}()
	return pending
})

// A single copy direction owns the reader, including its completion signal.
type socketReader struct {
	raw        syscall.RawConn
	pending    chan<- *socketReader
	afterPause io.Reader
	done       chan struct{}
	attempt    func(uintptr) bool
	first      bool
	fd         int
	buf        []byte
	n          int
	err        error
}

func tunnelReader(conn *net.TCPConn) io.Reader {
	raw, err := conn.SyscallConn()
	if err != nil {
		return conn
	}
	r := &socketReader{raw: raw, pending: tunnelReads(), done: make(chan struct{}, 1)}
	r.attempt = r.tryRead
	return r
}

// A paced read consumes queued bytes or EOF immediately. End the raw
// callback even on EAGAIN: only the ordinary TCP read after the pause
// may wait for readiness, with the current deadline and close state.
func pacedTunnelReader(conn *net.TCPConn) io.Reader {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil
	}
	r := &socketReader{raw: raw, afterPause: conn}
	r.attempt = r.readOnce
	return r
}

func (r *socketReader) readOnce(fd uintptr) bool {
	r.fd = int(fd)
	r.receive()
	return true
}

func (r *socketReader) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	// If the last read filled a buffer of this size, try the next one
	// directly. There may already be more data than fits in a single read.
	r.buf, r.first = buf, r.n < len(buf)
	err := r.raw.Read(r.attempt)
	r.buf = nil
	if err != nil {
		return 0, err
	}
	if r.err == syscall.EAGAIN && r.afterPause != nil {
		yieldBulkThread()
		return r.afterPause.Read(buf)
	}
	return r.n, r.err
}

func (r *socketReader) tryRead(fd uintptr) bool {
	r.fd = int(fd)
	if r.first {
		r.first = false
		select {
		case r.pending <- r:
			// The descriptor is only valid inside this callback. Wait for
			// completion before releasing it, including during cancellation.
			<-r.done
			return r.err != syscall.EAGAIN
		default:
		}
	}
	// After EAGAIN the network poller wakes us when this socket is ready.
	r.receive()
	return r.err != syscall.EAGAIN
}

func (r *socketReader) receive() {
	for {
		r.n, r.err = syscall.Read(r.fd, r.buf)
		if r.err != syscall.EINTR {
			break
		}
	}
	if r.err != nil {
		r.n = 0
	} else if r.n == 0 {
		r.err = io.EOF
	}
}

// A busy TCP stream can forward each read on the same thread, without
// a cross-thread handoff on each small segment. Bound the number of threads
// held even when a peer stalls. Other streams use the shared read queue.
var bulkThreads = make(chan struct{}, 8)

func bindBulkThread(dst net.Conn) func() {
	if _, ok := dst.(*net.TCPConn); !ok {
		return nil
	}
	select {
	case bulkThreads <- struct{}{}:
		runtime.LockOSThread()
		return func() {
			runtime.UnlockOSThread()
			<-bulkThreads
		}
	default:
		return nil
	}
}

// Give TCP a chance to coalesce incoming segments on a pinned copy thread.
// The previous write is complete. Never wait for a minimum byte count or
// retry a sleep interrupted by a signal.
func yieldBulkThread() {
	delay := syscall.NsecToTimespec(int64(time.Microsecond))
	_ = syscall.Nanosleep(&delay, nil)
}
