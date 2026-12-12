package grpcapi

import (
	"context"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"io"
	"logos.local/orchestrator/grpcapi/wire"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestGenerateStreamsCancelsAndAdmitsOnlyPublicOperations(t *testing.T) {
	cancelled := make(chan bool, 1)
	server := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Logos_key") != "key" || r.Header.Get("Authorization") != "" || r.Header.Get("Policy") != "test" {
			t.Error("wrong request")
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"stream":true}` {
			t.Error(string(body))
		}
		w.Write([]byte("first"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		cancelled <- true
	}))
	l := bufconn.Listen(1 << 20)
	go server.Serve(l)
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///fixture", grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return l.Dial() }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := wire.NewLogosClient(conn)
	for _, tc := range []struct {
		path, key, payload string
		code               codes.Code
	}{
		{"chat/completions", "", "{}", codes.Unauthenticated}, {"chat/completions", "key", "bad", codes.InvalidArgument}, {"/internal/cloud_model_sync_status", "key", "{}", codes.InvalidArgument},
	} {
		stream, e := c.Generate(t.Context(), &wire.GenerateRequest{Path: tc.path, Payload: tc.payload, Metadata: map[string]string{"logos_key": tc.key}})
		if e != nil {
			t.Fatal(e)
		}
		_, e = stream.Recv()
		if status.Code(e) != tc.code {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stream, e := c.Generate(ctx, &wire.GenerateRequest{Path: "chat/completions", Payload: "{}", Metadata: map[string]string{"logos_key": "key", "Policy": "test", "Authorization": "untrusted"}})
	if e != nil {
		t.Fatal(e)
	}
	chunk, e := stream.Recv()
	if e != nil || string(chunk.Chunk) != "first" {
		t.Fatal(chunk, e)
	}
	cancel()
	if _, e = stream.Recv(); status.Code(e) != codes.Canceled {
		t.Fatal(e)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("upstream context was not cancelled")
	}
}
