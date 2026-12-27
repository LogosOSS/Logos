package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"testing"
	"time"
)

type connectUploadSink struct {
	net.Conn
	first   int
	content bytes.Buffer
}

func (sink *connectUploadSink) Write(data []byte) (int, error) {
	if sink.first == 0 {
		sink.first = len(data)
	}
	return sink.content.Write(data)
}

func TestConnectReadAheadForwardedTogether(t *testing.T) {
	payload := bytes.Repeat([]byte{0x42}, 6<<10)
	header := []byte("CONNECT packages.example:443 HTTP/1.1\r\n\r\n")
	tail := []byte("later bytes")
	input := io.MultiReader(bytes.NewReader(append(header, payload...)), bytes.NewReader(tail))
	reader := bufio.NewReaderSize(input, headerLimit+4)
	if _, _, _, err := readConnect(reader); err != nil {
		t.Fatal(err)
	}
	src, peer := net.Pipe()
	defer src.Close()
	defer peer.Close()
	sink := new(connectUploadSink)
	forwardStream(sink, src, reader, time.Minute)
	if sink.first != len(payload) || !bytes.Equal(sink.content.Bytes(), append(payload, tail...)) {
		t.Fatalf("forwarded %d bytes in first write, %d total", sink.first, sink.content.Len())
	}
}
