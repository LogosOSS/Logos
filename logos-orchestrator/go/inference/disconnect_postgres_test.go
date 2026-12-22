package inference

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/worker"
)

func TestClientClosedLocalStreamSettlesReceivedUsage(t *testing.T) {
	const text = "data: {\"choices\":[{\"delta\":{\"content\":\"ä🤖345\"}}]}\n\n"
	const usage = "data: {\"usage\":{\"prompt_tokens\":13,\"completion_tokens\":701,\"total_tokens\":714}}\n\n"
	for _, tc := range []struct {
		name, chunk       string
		tokens, estimated int
	}{
		{"partial", text, 2, 1},
		{"already measured", text + usage, 701, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoutingFixture(t)
			_, _, response, send := beginLocalRequest(t, f, "chat/completions", true)
			send(worker.Frame{Type: "stream_start", StatusCode: 200, ContentType: "text/event-stream"})
			send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(tc.chunk))})
			res := <-response
			if res == nil {
				t.Fatal("no response headers")
			}
			id := res.Header.Get("X-Request-ID")
			if err := res.Body.Close(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(4 * time.Second)
			for {
				var finalized bool
				var status, message string
				var raw []byte
				err := f.db.QueryRow(`SELECT coalesce(cost_finalized,false),coalesce(result_status::text,''),coalesce(error_message,''),
       (select coalesce(jsonb_object_agg(tt.name,u.token_count),'{}') from usage_tokens u join token_types tt on tt.id=u.type_id where u.log_entry_id=l.id)
       FROM log_entry l WHERE l.request_id=$1`, id).Scan(&finalized, &status, &message, &raw)
				if err != nil {
					t.Fatal(err)
				}
				if finalized {
					var counts map[string]int
					if err = json.Unmarshal(raw, &counts); err != nil {
						t.Fatal(err)
					}
					if status != "error" || !strings.Contains(message, "Client disconnected") || counts["billed_requests"] != 1 || counts["usage_estimated"] != tc.estimated ||
						counts["prompt_tokens"] < 1 || counts["completion_tokens"] != tc.tokens || counts["total_tokens"] != counts["prompt_tokens"]+tc.tokens ||
						counts["billed_output_characters"] != 5 {
						t.Fatalf("status=%s message=%s counts=%v", status, message, counts)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("pending after client close")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}
