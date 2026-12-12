//go:build linux && (amd64 || arm64)

package main

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// Forward the origin response with Linux splice(2).
// Go's network poller also interrupts splice at the read deadline.
func copyTCPStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) bool {
	source, ok := src.(*net.TCPConn)
	if !ok {
		return false
	}
	target, ok := dst.(*net.TCPConn)
	if !ok {
		return false
	}
	raw, err := source.SyscallConn()
	if err != nil {
		return false
	}
	// The CONNECT reader carries TLS handshake records, window updates and
	// requests towards the origin. A regular read/write avoids two splice
	// syscalls and an intermediate pipe per small control frame.
	if reader != src {
		return false
	}
	// End each splice turn after a bounded amount of data so a bulk download
	// cannot monopolize a worker thread while other tunnels are ready.
	const quantum = 128 << 10
	// Bound unsent data on the downstream socket so one long response cannot
	// fill the transmit queue ahead of every other ready tunnel. This leaves
	// the TCP window and data already in flight under kernel autotuning.
	const tcpNotSentLowAt = 25 // TCP_NOTSENT_LOWAT in linux/tcp.h
	if out, err := target.SyscallConn(); err == nil {
		_ = out.Control(func(fd uintptr) {
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpNotSentLowAt, quantum)
		})
	}
	limited := io.LimitedReader{R: source}
	next := idleTimeout
	source.SetReadDeadline(time.Now().Add(next))
	for {
		limited.N = quantum
		_, err := io.Copy(dst, &limited)
		if err == nil && limited.N == 0 {
			runtime.Gosched()
			continue
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return true
		}
		// Consult TCP_INFO only when the timer expires. The kernel tracks the
		// last incoming data independently of the size and speed of each copy.
		idle, err := receiveIdle(raw)
		if err != nil || idle >= idleTimeout {
			return true
		}
		next = idleTimeout - idle
		source.SetReadDeadline(time.Now().Add(next))
	}
}

func receiveIdle(raw syscall.RawConn) (time.Duration, error) {
	var info syscall.TCPInfo
	size := uint32(unsafe.Sizeof(info))
	var errno syscall.Errno
	err := raw.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.IPPROTO_TCP, syscall.TCP_INFO,
			uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&size)), 0)
	})
	if err != nil {
		return 0, err
	}
	if errno != 0 {
		return 0, errno
	}
	return time.Duration(info.Last_data_recv) * time.Millisecond, nil
}
