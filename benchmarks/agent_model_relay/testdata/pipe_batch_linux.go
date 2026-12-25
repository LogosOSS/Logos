//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

// A pipe combines immediately available TCP fragments into one kernel-side
// transfer. No encrypted payload is copied through userspace.
func copyTCPStream(dst, src net.Conn, reader io.Reader, idle time.Duration) bool {
	s, ok := src.(*net.TCPConn)
	if !ok {
		return false
	}
	d, ok := dst.(*net.TCPConn)
	if !ok {
		return false
	}
	input, err := s.SyscallConn()
	if err != nil {
		return false
	}
	output, err := d.SyscallConn()
	if err != nil {
		return false
	}
	var pipe [2]int
	if syscall.Pipe2(pipe[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK) != nil {
		return false
	}
	defer syscall.Close(pipe[0])
	defer syscall.Close(pipe[1])
	const limit = 256 << 10
	syscall.Syscall(syscall.SYS_FCNTL, uintptr(pipe[0]), syscall.F_SETPIPE_SZ, limit)
	if b, ok := reader.(*bufio.Reader); ok && b.Buffered() > 0 {
		prefix, err := b.Peek(b.Buffered())
		if err != nil {
			return true
		}
		if _, err = d.Write(prefix); err != nil {
			return true
		}
		b.Discard(len(prefix))
	}
	lastRead := time.Now()
	s.SetReadDeadline(lastRead.Add(idle))
	transferred := false
	for {
		available := 0
		var readErr error
		err = input.Read(func(fd uintptr) bool {
			for available < limit {
				n, e := syscall.Splice(int(fd), nil, pipe[1], nil, limit-available, 2)
				if n > 0 {
					available += int(n)
				}
				if e == syscall.EINTR {
					continue
				}
				if e == syscall.EAGAIN {
					return available > 0
				}
				if e != nil {
					readErr = e
					return true
				}
				if n == 0 {
					readErr = io.EOF
					return true
				}
			}
			return true
		})
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) && time.Until(lastRead.Add(idle)) > 0 {
				s.SetReadDeadline(lastRead.Add(idle))
				continue
			}
			return true
		}
		if available > 0 {
			lastRead = time.Now()
			transferred = true
			var writeErr error
			err = output.Write(func(fd uintptr) bool {
				for available > 0 {
					count := min(available, 64<<10)
					flags := 2
					if count < available {
						flags |= 4
					}
					n, e := syscall.Splice(pipe[0], nil, int(fd), nil, count, flags)
					if n > 0 {
						available -= int(n)
					}
					if e == syscall.EINTR {
						continue
					}
					if e == syscall.EAGAIN {
						return false
					}
					if e != nil || n == 0 {
						writeErr = e
						if e == nil {
							writeErr = io.ErrShortWrite
						}
						return true
					}
				}
				return true
			})
			if err != nil || writeErr != nil {
				return true
			}
		}
		if readErr != nil {
			if !transferred && (readErr == syscall.EINVAL || readErr == syscall.ENOSYS || readErr == syscall.EPERM) {
				return false
			}
			return true
		}
	}
}
