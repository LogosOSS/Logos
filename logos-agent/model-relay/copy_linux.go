//go:build linux && (amd64 || arm64)

package main

import (
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// io.Copy lets the TCP connections use Linux splice(2). A buffered CONNECT
// reader writes any bytes after its headers before handing off its socket.
// Go's network poller also interrupts splice at the read deadline.
func copyTCPStream(dst, src net.Conn, reader io.Reader, idleTimeout time.Duration) bool {
	source, ok := src.(*net.TCPConn)
	if !ok {
		return false
	}
	if _, ok := dst.(*net.TCPConn); !ok {
		return false
	}
	raw, err := source.SyscallConn()
	if err != nil {
		return false
	}
	next := idleTimeout
	for {
		source.SetReadDeadline(time.Now().Add(next))
		_, err := io.Copy(dst, reader)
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
