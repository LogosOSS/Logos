package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"os"
	"regexp"
	"strconv"
	"sync"
	"time"
)

var grantRequest = regexp.MustCompile("^([0-9]{1,12}) ([0-9a-f]{64})\n$")

// Only the runner and egress proxy share this socket. Core credentials stay on the runner.
func (w *worker) startGrantSocket(ctx context.Context, tasks *sync.WaitGroup) error {
	path := os.Getenv("LOGOS_AGENT_EGRESS_GRANT_SOCKET")
	if path == "" {
		return nil
	}
	// The installation lock gives this worker exclusive ownership. A killed
	// worker leaves the socket inode behind until its successor takes over.
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return errors.New("grant socket path is occupied")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		err = os.Chown(path, -1, 65534)
	}
	if err == nil {
		err = os.Chmod(path, 0660)
	}
	if err != nil {
		l.Close()
		return err
	}
	tasks.Go(func() {
		defer l.Close()
		stop := context.AfterFunc(ctx, func() { l.Close() })
		defer stop()
		var clients sync.WaitGroup
		defer clients.Wait()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			clients.Go(func() { w.replyGrant(ctx, c) })
		}
	})
	return nil
}

func (w *worker) replyGrant(parent context.Context, c net.Conn) {
	defer c.Close()
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	until, _ := ctx.Deadline()
	if c.SetDeadline(until) != nil {
		return
	}
	line, err := bufio.NewReaderSize(c, 128).ReadSlice('\n')
	var policy any
	if match := grantRequest.FindSubmatch(line); err == nil && match != nil {
		id, _ := strconv.ParseInt(string(match[1]), 10, 64)
		var grant struct {
			Status       string
			TokenHash    string `json:"token_hash"`
			Hosts        []string
			Unrestricted bool
		}
		err = w.core.call(ctx, "store/egress_grant", record{"session_id": id}, &grant)
		if err == nil && grant.Status == "running" && subtle.ConstantTimeCompare(match[2], []byte(grant.TokenHash)) == 1 {
			policy = record{"hosts": grant.Hosts, "unrestricted": grant.Unrestricted}
		}
	}
	_ = json.NewEncoder(c).Encode(policy)
}
