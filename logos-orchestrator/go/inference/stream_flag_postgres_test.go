package inference

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/worker"
)

type dispatchedPayload struct {
	Stream  any
	Format  string `json:"response_format"`
	Options struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Upload struct{ Fields [][2]string } `json:"_logos_multipart"`
}

// Drive the public orchestrator handler with the original body and the
// deployment selector attached by the gateway. Inspect the worker command.
func localStreamRequest(t *testing.T, f routingFixture, req *http.Request, action string, frames ...worker.Frame) (*httptest.ResponseRecorder, dispatchedPayload) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	api := API{DB: f.db, Candidates: f.candidates, Auth: &identity.Public{Store: identity.Postgres{DB: f.db}}, Workers: worker.NewRegistry(time.Minute), Live: &monitoring.Live{}}
	peer := streamWorker(t, ctx, api.Workers, f)
	mux := http.NewServeMux()
	api.Routes(mux)
	req.Header.Set("X-Logos-Gateway-Local-Deployment", fmt.Sprintf("%d/~%d", f.model, f.provider))
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); mux.ServeHTTP(rec, req.WithContext(ctx)) }()
	defer func() { cancel(); <-done }()
	var cmd struct {
		ID     string `json:"cmd_id"`
		Action string
		Params struct{ Payload dispatchedPayload }
	}
	if err := wsjson.Read(ctx, peer, &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.Action != action {
		t.Fatalf("worker command %q, want %q", cmd.Action, action)
	}
	for _, frame := range frames {
		frame.ID = cmd.ID
		if err := wsjson.Write(ctx, peer, frame); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return rec, cmd.Params.Payload
}

func TestLocalChatStreamFlagDispatch(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "120")
	f := newRoutingFixture(t)
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		flag          string
		frames        []worker.Frame
		code          int
		media, status string
	}{
		{`"true"`, []worker.Frame{
			{Type: "stream_start", StatusCode: 200, ContentType: "text/event-stream"},
			{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(done))},
			{Type: "stream_end", Success: true},
		}, 200, "text/event-stream", "success"},
		{`1`, []worker.Frame{{Type: "stream_end", StatusCode: 504, Error: "no reply"}}, 504, "application/json", "timeout"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":%s}`, f.name, tc.flag)))
			req.Header.Set("Authorization", "Bearer "+f.name)
			req.Header.Set("Content-Type", "application/json")
			rec, p := localStreamRequest(t, f, req, "infer_stream", tc.frames...)
			if p.Stream != true || !p.Options.IncludeUsage {
				t.Fatalf("worker stream=%v, usage=%v", p.Stream, p.Options.IncludeUsage)
			}
			if rec.Code != tc.code || rec.Header().Get("Content-Type") != tc.media || (tc.code == 200 && rec.Body.String() != done) || (tc.code != 200 && !json.Valid(rec.Body.Bytes())) {
				t.Fatalf("HTTP %d, headers %v, body %s", rec.Code, rec.Header(), rec.Body)
			}
			checkStreamSettlement(t, f, rec.Header().Get("X-Request-ID"), tc.status)
		})
	}
}

func TestLocalWhisperStreamFlagDispatch(t *testing.T) {
	f := newRoutingFixture(t)
	alias := f.name
	f.name = "whisper-" + alias
	f.exec("UPDATE models SET name=$2 WHERE id=$1", f.model, f.name)
	f.exec("INSERT INTO model_aliases(model_id,alias) VALUES($1,$2)", f.model, alias)
	for _, tc := range []struct{ path, model string }{
		{"transcriptions", f.name}, {"translations", alias},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			for _, field := range [][2]string{{"model", tc.model}, {"stream", "true"}, {"response_format", "text"}} {
				if err := writer.WriteField(field[0], field[1]); err != nil {
					t.Fatal(err)
				}
			}
			file, err := writer.CreateFormFile("file", "sample.wav")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = file.Write([]byte("fixture")); err != nil {
				t.Fatal(err)
			}
			if err = writer.Close(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/v1/audio/"+tc.path, &body)
			req.Header.Set("Authorization", "Bearer "+alias)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			result := json.RawMessage(`{"status_code":200,"body":{"duration":1.25,"text":"sample"}}`)
			rec, p := localStreamRequest(t, f, req, "infer", worker.Frame{Type: "command_result", Success: true, Result: result})
			fields := map[string]string{}
			for _, pair := range p.Upload.Fields {
				fields[pair[0]] = pair[1]
			}
			if p.Stream != "false" || fields["stream"] != "false" || p.Format != "verbose_json" || fields["response_format"] != "verbose_json" || fields["model"] != f.name {
				t.Fatalf("worker stream=%v, format=%q, form=%v", p.Stream, p.Format, fields)
			}
			if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" || rec.Body.String() != "sample" {
				t.Fatalf("HTTP %d, headers %v, body %s", rec.Code, rec.Header(), rec.Body)
			}
			id := rec.Header().Get("X-Request-ID")
			checkStreamSettlement(t, f, id, "success")
			var ms int
			err = f.db.QueryRow(`SELECT u.token_count FROM log_entry l JOIN usage_tokens u ON u.log_entry_id=l.id JOIN token_types t ON t.id=u.type_id WHERE l.request_id=$1 AND t.name='audio_milliseconds'`, id).Scan(&ms)
			if err != nil || ms != 1250 {
				t.Fatalf("audio milliseconds %d, error %v", ms, err)
			}
		})
	}
}
