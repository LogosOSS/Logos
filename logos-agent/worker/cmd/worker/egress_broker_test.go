package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunnerPublishesUnrestrictedGrantOnPrivateSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "grant-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "g")
	t.Setenv("LOGOS_AGENT_EGRESS_GRANT_SOCKET", socket)
	w := followupFixture(t, record{}).s.w
	digest := strings.Repeat("a", 64)
	w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var input struct {
			Session int `json:"session_id"`
		}
		if !strings.HasSuffix(req.URL.Path, "/store/egress_grant") || json.NewDecoder(req.Body).Decode(&input) != nil || input.Session != 7 {
			t.Error("unexpected core lookup")
		}
		return response(200, record{"status": "running", "token_hash": digest, "hosts": []string{}, "unrestricted": true}), nil
	})
	var tasks sync.WaitGroup
	ctx, cancel := context.WithCancel(t.Context())
	defer tasks.Wait()
	defer cancel()
	if err := w.startGrantSocket(ctx, &tasks); err != nil {
		t.Fatal(err)
	}
	client, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(client, "7 "+digest+"\n"); err != nil {
		t.Fatal(err)
	}
	var policy record
	if err := json.NewDecoder(client).Decode(&policy); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(policy, record{"unrestricted": true, "hosts": []any{}}) {
		t.Error("unexpected grant, expected only the unrestricted policy with an empty host list")
	}
}
