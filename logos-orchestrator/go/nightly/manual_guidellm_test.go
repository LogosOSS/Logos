package nightly

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Runs the installed GuideLLM CLI offline against a local Hugging Face dataset,
// tokenizer and authenticated streaming endpoint in the release environment.
func TestInstalledGuideLLMMeasuresLocalDataset(t *testing.T) {
	if os.Getenv("LOGOS_TEST_GUIDELLM") != "1" {
		t.Skip("set LOGOS_TEST_GUIDELLM=1 in the GuideLLM runtime")
	}
	work := t.TempDir()
	t.Chdir(work)
	t.Setenv("HF_HOME", filepath.Join(work, "hf"))
	t.Setenv("HF_HUB_OFFLINE", "1")
	t.Setenv("HF_DATASETS_OFFLINE", "1")
	t.Setenv("HF_HUB_DISABLE_TELEMETRY", "1")
	t.Setenv("TOKENIZERS_PARALLELISM", "false")
	files := map[string]string{
		"fixture/dataset/test.jsonl":          "{\"question\":\"one\"}\n{\"question\":\"two\"}\n",
		"fixture/model/config.json":           `{"model_type":"bert"}`,
		"fixture/model/tokenizer_config.json": `{"tokenizer_class":"BertTokenizer","unk_token":"[UNK]","chat_template":"{% for message in messages %}{{ message['content'] }}{% endfor %}"}`,
		"fixture/model/vocab.txt":             "[UNK]\n[CLS]\n[SEP]\n[PAD]\n[MASK]\none\ntwo\nanswer\n",
	}
	for name, content := range files {
		if e := os.MkdirAll(filepath.Dir(name), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(name, []byte(content), 0600); e != nil {
			t.Fatal(e)
		}
	}
	var calls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get(tokenHeader) != "test-affinity" {
			http.Error(w, "invalid affinity", http.StatusUnauthorized)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"row\",\"object\":\"chat.completion.chunk\",\"model\":\"fixture/model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"row\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n")
	}))
	defer peer.Close()
	s := initialRun()
	s.Dataset, s.Subset, s.Samples = "fixture/dataset", "default", 2
	h := make(http.Header)
	h.Set(tokenHeader, "test-affinity")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	report, err := guidellmReport(ctx, peer.URL, benchmarkTarget{target: target{Name: "fixture/model", Kind: "logosnode"}}, h, s)
	if err != nil {
		t.Fatal(err)
	}
	runs := arr(report["benchmarks"])
	if calls.Load() != 2 || len(runs) != 1 || numeric(sub(runs[0], "metrics", "request_totals", "successful")) != 2 {
		t.Fatalf("requests=%d successful=%v", calls.Load(), runs)
	}
}
