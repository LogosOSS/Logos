// Package grpcapi serves the existing Logos.Generate streaming contract.
package grpcapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"logos.local/orchestrator/grpcapi/wire"
	"logos.local/orchestrator/protocols"
)

type service struct {
	wire.UnimplementedLogosServer
	handler http.Handler
}

func New(handler http.Handler) *grpc.Server {
	server := grpc.NewServer()
	wire.RegisterLogosServer(server, &service{handler: handler})
	return server
}
func (s *service) Generate(input *wire.GenerateRequest, stream grpc.ServerStreamingServer[wire.GenerateResponse]) (err error) {
	key := input.Metadata["logos_key"]
	if strings.TrimSpace(key) == "" {
		return status.Error(codes.Unauthenticated, "Missing logos_key")
	}
	var data map[string]json.RawMessage
	if json.Unmarshal([]byte(input.Payload), &data) != nil || data == nil {
		return status.Error(codes.InvalidArgument, "Invalid JSON payload")
	}
	if _, ok := data["stream"]; !ok {
		data["stream"] = json.RawMessage("true")
	}
	uri := "/" + strings.TrimPrefix(input.Path, "/")
	if uri == "/" {
		uri = "/v1/chat/completions"
	}
	if _, ok := protocols.LocalOperation(uri); !ok {
		uri = "/v1" + uri
		if _, ok := protocols.LocalOperation(uri); !ok {
			return status.Error(codes.InvalidArgument, "Unknown inference operation")
		}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return status.Error(codes.InvalidArgument, "Invalid JSON payload")
	}
	r, err := http.NewRequestWithContext(stream.Context(), "POST", uri, bytes.NewReader(raw))
	if err != nil {
		return status.Error(codes.InvalidArgument, "Invalid inference request")
	}
	r.Header.Set("Logos_Key", key)
	r.Header.Set("Content-Type", "application/json")
	for k, v := range input.Metadata {
		switch http.CanonicalHeaderKey(k) {
		case "X-Logos-Workflow-Tag", "Logos-Workflow-Tag", "Logos-Context", "Logos_context", "Logos-Logging", "Logos_logging", "X-Logos-Provider", "Anthropic-Version", "Anthropic-Beta", "Idempotency-Key", "Accept":
			r.Header.Set(k, v)
		}
	}
	if p, ok := peer.FromContext(stream.Context()); ok && p.Addr != nil {
		r.RemoteAddr = p.Addr.String()
	}
	w := &streamWriter{header: make(http.Header), stream: stream}
	defer func() {
		if v := recover(); v != nil {
			if v != http.ErrAbortHandler {
				panic(v)
			}
			err = status.Error(codes.Unavailable, "Inference stream interrupted")
		}
	}()
	s.handler.ServeHTTP(w, r)
	if e := stream.Context().Err(); e != nil {
		return status.FromContextError(e).Err()
	}
	if w.err != nil {
		return w.err
	}
	if w.code >= 300 {
		code := codes.Unavailable
		switch w.code {
		case 400, 422:
			code = codes.InvalidArgument
		case 401:
			code = codes.Unauthenticated
		case 403:
			code = codes.PermissionDenied
		case 404:
			code = codes.NotFound
		case 429:
			code = codes.ResourceExhausted
		case 504:
			code = codes.DeadlineExceeded
		case 500:
			code = codes.Internal
		}
		var body struct {
			Error  struct{ Message string }
			Detail string
		}
		_ = json.Unmarshal(w.problem.Bytes(), &body)
		detail := body.Error.Message
		if detail == "" {
			detail = body.Detail
		}
		if detail == "" {
			detail = http.StatusText(w.code)
		}
		return status.Error(code, detail)
	}
	return nil
}

type streamWriter struct {
	header  http.Header
	stream  grpc.ServerStreamingServer[wire.GenerateResponse]
	code    int
	problem bytes.Buffer
	err     error
}

func (w *streamWriter) Header() http.Header { return w.header }
func (w *streamWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *streamWriter) Flush() { w.WriteHeader(200) }
func (w *streamWriter) Write(b []byte) (int, error) {
	w.WriteHeader(200)
	if w.code >= 300 {
		w.problem.Write(b[:min(len(b), max(0, 8192-w.problem.Len()))])
		return len(b), nil
	}
	n := 0
	for len(b) > 0 {
		size := min(len(b), 1<<20)
		if w.err != nil {
			return n, w.err
		}
		w.err = w.stream.Send(&wire.GenerateResponse{Chunk: bytes.Clone(b[:size])})
		if w.err != nil {
			return n, w.err
		}
		b = b[size:]
		n += size
	}
	return n, nil
}
