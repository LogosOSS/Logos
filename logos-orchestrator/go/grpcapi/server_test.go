package grpcapi

import (
	"bytes"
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
	"strconv"
	"testing"
	"time"
)

func TestGenerateStreamsCancelsAndAdmitsOnlyPublicOperations(t *testing.T) {
	cancelled := make(chan bool, 1)
	server := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Logos_key") != "key" || r.Header.Get("Authorization") != "" || r.Header.Get("Logos-Context") != "test" {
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
	stream, e := c.Generate(ctx, &wire.GenerateRequest{Path: "chat/completions", Payload: "{}", Metadata: map[string]string{"logos_key": "key", "Logos-Context": "test", "Authorization": "untrusted"}})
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

func TestGenerateMapsHTTPFailureAndBoundsChunks(t *testing.T) {
	large := bytes.Repeat([]byte("x"), (1<<20)+37)
	srv := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Error(r.URL.Path)
		}
		switch op := r.Header.Get("Logos-Context"); op {
		case "abort":
			panic(http.ErrAbortHandler)
		case "large":
			w.Write(large)
		default:
			code, _ := strconv.Atoi(op)
			w.WriteHeader(code)
			switch code {
			case 400:
				io.WriteString(w, `{"error":{"message":"invalid"}}`)
			case 422:
				io.WriteString(w, `{"detail":"invalid field"}`)
			}
		}
	}))
	l := bufconn.Listen(1 << 20)
	go srv.Serve(l)
	defer srv.Stop()
	conn, err := grpc.NewClient("passthrough:///fixture", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := wire.NewLogosClient(conn)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	generate := func(action string) grpc.ServerStreamingClient[wire.GenerateResponse] {
		t.Helper()
		stream, err := client.Generate(ctx, &wire.GenerateRequest{Payload: "{}", Metadata: map[string]string{"logos_key": "fixture", "Logos-Context": action}})
		if err != nil {
			t.Fatal(err)
		}
		return stream
	}
	for op, want := range map[string]codes.Code{"400": codes.InvalidArgument, "422": codes.InvalidArgument, "401": codes.Unauthenticated, "403": codes.PermissionDenied, "404": codes.NotFound, "429": codes.ResourceExhausted, "500": codes.Internal, "502": codes.Unavailable, "504": codes.DeadlineExceeded, "abort": codes.Unavailable} {
		_, err := generate(op).Recv()
		result := status.Convert(err)
		if result.Code() != want || op == "400" && result.Message() != "invalid" || op == "422" && result.Message() != "invalid field" {
			t.Errorf("%s: %v", op, err)
		}
	}
	stream := generate("large")
	var got []byte
	for {
		row, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil || len(row.Chunk) > 1<<20 {
			t.Fatal("invalid chunk", err)
		}
		got = append(got, row.Chunk...)
	}
	if !bytes.Equal(large, got) {
		t.Fatal("chunking changed payload")
	}
}
