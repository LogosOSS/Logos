package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"logos.local/bench/gateway-replay/internal/fixture"
	"net/http"
	"strings"
	"time"
)

func serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Input    string
		Model    string
		Messages []struct{ Content string }
		Stream   bool
		Options  struct {
			Include bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if r.Method != "POST" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 5<<20)).Decode(&req) != nil {
		http.Error(w, "invalid fixture", 400)
		return
	}
	api := strings.TrimPrefix(r.URL.Path, "/v1/")
	prompt := req.Input
	switch api {
	case "chat/completions":
		if len(req.Messages) != 1 {
			http.Error(w, "expected one message", 400)
			return
		}
		prompt = req.Messages[0].Content
	case "responses":
	case "embeddings":
		if req.Stream {
			http.Error(w, "embeddings cannot stream", 400)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	s, err := fixture.Parse(prompt)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if req.Model == "" && r.Header.Get("Authorization") == "Bearer bench-upstream-key" {
		http.Error(w, "provider request missing the selected model", 422)
		return
	}
	if req.Model == "bench-cloud-model" {
		if r.Header.Get("Authorization") != "Bearer bench-upstream-key" || (api == "chat/completions" && req.Stream && !req.Options.Include) {
			http.Error(w, "cloud credential or stream options mismatch", 403)
			return
		}
	} else if req.Model != "bench-local-model" || r.Header.Get("Authorization") != "Bearer lg-bench-gw-0000" {
		http.Error(w, "orchestrator credential mismatch", 403)
		return
	}
	started := time.Now()
	wait := func(ms int) { time.Sleep(time.Until(started.Add(time.Duration(ms) * time.Millisecond))) }
	result := func() map[string]any {
		return map[string]any{"fixture_id": s.ID, "service_ns": time.Since(started).Nanoseconds(), "model": req.Model}
	}
	usage := map[string]int{"prompt_tokens": s.Input, "completion_tokens": s.Output, "total_tokens": s.Input + s.Output}
	if api == "responses" {
		usage = map[string]int{"input_tokens": s.Input, "output_tokens": s.Output, "total_tokens": s.Input + s.Output}
	}
	if api == "embeddings" {
		delete(usage, "completion_tokens")
	}
	if s.Fail {
		wait(s.HoldMS)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s.Status())
		v := result()
		v["error"] = "modeled upstream failure"
		json.NewEncoder(w).Encode(v)
		return
	}
	if !req.Stream {
		wait(s.HoldMS)
		w.Header().Set("Content-Type", "application/json")
		v := result()
		v["usage"] = usage
		switch api {
		case "embeddings":
			vector := make([]float64, 1536)
			for i := range vector {
				vector[i] = float64(i%37) / 37
			}
			v["data"] = []any{map[string]any{"object": "embedding", "index": 0, "embedding": vector}}
		case "responses":
			v["object"] = "response"
			v["status"] = "completed"
			v["output"] = []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": strings.Repeat("out ", s.Output)}}}}
		default:
			v["choices"] = []any{map[string]any{"message": map[string]string{"content": strings.Repeat("out ", s.Output)}}}
		}
		json.NewEncoder(w).Encode(v)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	ctl := http.NewResponseController(w)
	event := func(v map[string]any) bool {
		b, _ := json.Marshal(v)
		_, err := fmt.Fprintf(w, "data: %s\n\n", b)
		return err == nil && ctl.Flush() == nil
	}
	chunks := min(64, max(1, s.Output))
	for i := 0; i < chunks; i++ {
		delay := s.FirstMS + (s.HoldMS-s.FirstMS)*i/max(1, chunks-1)
		wait(delay)
		v := result()
		delta := strings.Repeat("out ", (i+1)*s.Output/chunks-i*s.Output/chunks)
		if api == "responses" {
			v["type"] = "response.output_text.delta"
			v["delta"] = delta
		} else {
			v["choices"] = []any{map[string]any{"delta": map[string]string{"content": delta}}}
		}
		if !event(v) {
			return
		}
	}
	wait(s.HoldMS)
	v := result()
	if api == "responses" {
		v["type"] = "response.completed"
		v["response"] = map[string]any{"object": "response", "status": "completed", "usage": usage}
		event(v)
		return
	}
	v["usage"] = usage
	v["choices"] = []any{}
	if event(v) {
		fmt.Fprint(w, "data: [DONE]\n\n")
		ctl.Flush()
	}
}
func main() {
	addr := flag.String("listen", "127.0.0.1:29100", "listen address of the synthetic provider")
	cert := flag.String("tls-cert", "", "PEM certificate for the synthetic provider")
	key := flag.String("tls-key", "", "matching TLS private key")
	flag.Parse()
	s := http.Server{Addr: *addr, Handler: http.HandlerFunc(serve), ReadHeaderTimeout: 5 * time.Second}
	if *cert != "" || *key != "" {
		log.Fatal(s.ListenAndServeTLS(*cert, *key))
	}
	log.Fatal(s.ListenAndServe())
}
