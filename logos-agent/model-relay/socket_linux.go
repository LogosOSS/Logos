package main

import (
	"io"
	"net"
	"runtime"
	"sync"
	"syscall"
)

// Serialize the first nonblocking read attempt on one OS thread. During
// sustained transfers this lets TCP coalesce more incoming segments and
// reduces short reads and writes. Never put a readiness wait on this thread.
// A full queue falls back to the caller, so a busy proxy remains responsive.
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
	raw     syscall.RawConn
	pending chan<- *socketReader
	done    chan struct{}
	attempt func(uintptr) bool
	first   bool
	fd      int
	buf     []byte
	n       int
	err     error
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

func (r *socketReader) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	r.buf, r.first = buf, true
	err := r.raw.Read(r.attempt)
	r.buf = nil
	if err != nil {
		return 0, err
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
