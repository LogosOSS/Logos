package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestLogFlushBeforeEOFAndAfterBackpressure(t *testing.T) {
	for _, n := range []int{1, 3, 2021} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := followupFixture(t, record{"id": 9})
				reader, writer := io.Pipe()
				f.s.w.engine = &engine{http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: reader}, nil
				})}}
				inner := f.s.w.core.http.Transport
				f.s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if n > 2000 {
						time.Sleep(time.Millisecond)
					}
					return inner.RoundTrip(req)
				})
				var data bytes.Buffer
				want := make([]string, n)
				for i := range want {
					want[i] = fmt.Sprintf("line %d", i)
					if n == 3 && i == 2 {
						want[i] = "[usage] in=4200"
					}
					data.WriteString(want[i] + "\n")
				}
				header := [8]byte{1}
				binary.BigEndian.PutUint32(header[4:], uint32(data.Len()))
				done := make(chan error, 1)
				go func() { done <- f.s.logs(t.Context(), 9, "box") }()
				if _, err := writer.Write(append(header[:], data.Bytes()...)); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if n == 3 {
					time.Sleep(time.Second)
					synctest.Wait()
					rows := f.writes["update_session_usage"]
					if len(f.writes["add_event"]) != 1 || len(rows) != 1 || rows[0]["tokens_in"] != 4200.0 || rows[0]["tokens_out"] != 0.0 {
						t.Fatal(f.writes)
					}
				}
				writer.Close()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("stream did not drain")
				}
				if n != 3 && len(f.writes["update_session_usage"]) > 0 {
					t.Fatal("ordinary log affected usage")
				}
				var got []string
				for _, event := range f.writes["add_event"] {
					for _, line := range event["payload"].(map[string]any)["lines"].([]any) {
						got = append(got, line.(string))
					}
				}
				if !slices.Equal(got, want) {
					t.Fatal("log order or length", len(got), n)
				}
			})
		})
	}
}
