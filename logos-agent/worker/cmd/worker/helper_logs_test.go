package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestHelperExitLogsBoundMultilineFramesAndRedactActiveCredentials(t *testing.T) {
	var data bytes.Buffer
	for _, s := range []string{"old\nkept-one\n", "line=", "fixture-test-token\n"} {
		var h [8]byte
		h[0] = 1
		binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
		data.Write(h[:])
		data.WriteString(s)
	}
	e := &engine{http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("tail") != "2" || req.URL.Path != "/v1.45/containers/helper/logs" {
			t.Fatalf("incorrect log route: %s", req.URL)
		}
		r := response(200, nil)
		r.Body = io.NopCloser(bytes.NewReader(data.Bytes()))
		return r, nil
	})}}
	got := e.helperOutput(t.Context(), "helper", 2, map[string]string{"GITHUB_TOKEN": "fixture-test-token"})
	if !slices.Equal(strings.Split(got, " / "), []string{"kept-one", "line=***"}) {
		t.Fatal(got)
	}
	if _, err := helperTail(bytes.NewReader(data.Bytes()[:7]), 2); err == nil {
		t.Fatal("truncated log frame accepted")
	}
}
