package main

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

type transferTransport struct{ body io.Reader }

func (f transferTransport) RoundTrip(*http.Request) (*http.Response, error) {
	time.Sleep(time.Millisecond)
	h := make(http.Header)
	h.Set("Request-ID", "7")
	h.Set("Tunnel-ID", "fixture")
	return &http.Response{StatusCode: http.StatusOK, ProtoMajor: 2, Header: h, Body: io.NopCloser(f.body)}, nil
}

type delayedObject struct{ step int }

func (r *delayedObject) Read(data []byte) (int, error) {
	r.step++
	time.Sleep(time.Duration(r.step) * time.Millisecond)
	switch r.step {
	case 1:
		return 0, nil
	case 2:
		return copy(data, block[:123]), nil
	case 3:
		return copy(data, block[123:]), nil
	default:
		return 0, io.EOF
	}
}

func TestTransferTimeToFirstBodyRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: transferTransport{&delayedObject{}}}
		got, err := transfer(client, 7, make([]byte, len(block)), time.Now().Add(-time.Second))
		if err != nil {
			t.Fatal(err)
		}
		// Headers at 1 ms. The empty read ends at 2 ms and the first data at 4 ms.
		// The remaining content takes 3 ms and the final EOF check takes 4 ms.
		want := transferTiming{StartUS: 1000000, HeadersUS: 1000, FilledUS: 7000, EOFUS: 11000, FirstBytes: 123, Reads: 2}
		if got.Transfer == nil || *got.Transfer != want {
			t.Fatalf("transfer timing = %+v, want %+v", got.Transfer, want)
		}
		if got.FirstUS != 4000 || got.TotalUS != 11000 {
			t.Fatalf("first read %d µs, completion %d µs", got.FirstUS, got.TotalUS)
		}
	})
}

func TestTransferRejectsWrongContent(t *testing.T) {
	for name, data := range map[string][]byte{
		"truncated": block[:len(block)-1],
		"extra":     append(bytes.Clone(block), 0),
		"different": make([]byte, len(block)),
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: transferTransport{bytes.NewReader(data)}}
			if _, err := transfer(client, 7, make([]byte, len(block)), time.Now().Add(-time.Second)); err == nil {
				t.Fatal("counted an invalid object")
			}
		})
	}
}
