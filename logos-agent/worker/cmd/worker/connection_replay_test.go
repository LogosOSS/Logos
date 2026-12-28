package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestStoreReusesReceiptAfterTruncatedClaimResponse(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan []byte, 2)
		transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serveClaimAttempt(t, server, requests)
			return client, nil
		}}
		c := coreClient{base: &url.URL{Scheme: "http", Host: "core.invalid"}, keyFile: key, http: &http.Client{Transport: transport}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		issued := time.Now().Unix()
		var result record
		if err := c.store(ctx, "claim_session", record{"session_id": 7}, true, &result); err != nil || len(requests) != 2 || idAt(result, "id") != 7 || result["status"] != "starting" {
			t.Fatalf("claim after %d attempts: %v %v", len(requests), result, err)
		}
		first, second := <-requests, <-requests
		var sent struct {
			Request string `json:"_request_id"`
			Issued  int64  `json:"_issued_at"`
			Session int64  `json:"session_id"`
		}
		if !bytes.Equal(first, second) || json.Unmarshal(first, &sent) != nil || !uuidPattern.MatchString(sent.Request) ||
			sent.Issued != issued || sent.Session != 7 {
			t.Fatal("claim or receipt changed on reconnect")
		}
	})
}

func serveClaimAttempt(t *testing.T, server net.Conn, requests chan []byte) {
	defer server.Close()
	r, err := http.ReadRequest(bufio.NewReader(server))
	if err != nil {
		t.Error(err)
		return
	}
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil || r.Method != "POST" || r.URL.Path != "/worker/v1/store/claim_session" {
		t.Errorf("unexpected claim %s %s: %v", r.Method, r.URL.Path, err)
		return
	}
	select {
	case requests <- body:
	default:
		t.Error("excess claim attempt")
		return
	}
	// Lose the connection after HTTP 200 but before the full JSON arrives.
	reply := `{"id":7,"status":"starting"}`
	size := len(reply)
	if len(requests) == 1 {
		reply = reply[:size/2]
	}
	fmt.Fprintf(server, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", size, reply)
}
