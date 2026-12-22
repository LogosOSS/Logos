package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func TestTunnelKeepsBytesBufferedAfterConnect(t *testing.T) {
	client, src := tcpPair(t)
	receiver, dst := tcpPair(t)
	buffered := bufio.NewReaderSize(src, 32<<10)
	header := []byte("CONNECT service.example:443 HTTP/1.1\r\n\r\n")
	first := bytes.Repeat([]byte{0xac}, 12<<10)
	for _, p := range [][]byte{header, first} {
		if _, err := client.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	src.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := buffered.Peek(len(header) + len(first)); err != nil {
		t.Fatal(err)
	}
	if _, err := buffered.Discard(len(header)); err != nil {
		t.Fatal(err)
	}
	go copyTunnel(dst, src, buffered)
	rest := bytes.Repeat([]byte{0x41, 0x52, 0x33}, 64<<10)
	receiver.SetReadDeadline(time.Now().Add(5 * time.Second))
	sent := make(chan error, 1)
	go func() {
		_, err := client.Write(rest)
		client.Close()
		sent <- err
	}()
	got, err := io.ReadAll(receiver)
	if err != nil || !bytes.Equal(got, append(first, rest...)) {
		t.Fatalf("received %d bytes: %v", len(got), err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
}

func TestTunnelReadinessDoesNotBlockAnotherConnection(t *testing.T) {
	_, src := tcpPair(t)
	conn := src.(*net.TCPConn)
	read := tunnelReader(conn)
	if n, err := read.Read(nil); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	stopped := make(chan error, 1)
	go func() { _, err := read.Read(make([]byte, 1)); stopped <- err }()
	otherWriter, other := tcpPair(t)
	other.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := otherWriter.Write([]byte("next")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(tunnelReader(other.(*net.TCPConn)), got); err != nil || string(got) != "next" {
		t.Fatal(string(got), err)
	}
	if err := conn.SetReadDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("idle reader outlived its deadline")
	}
}
