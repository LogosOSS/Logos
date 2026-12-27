package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"logos.local/bench/gateway-replay/internal/fixture"
)

type Bin struct {
	Label   string
	Sec, N  int
	Cloud   bool
	Success *bool
	Hold    int `json:"hold_ms"`
	First   int `json:"first_ms"`
	Input   int `json:"input_tokens"`
	Output  int `json:"output_tokens"`
}
type task struct {
	fixture.Spec
	cloud, stream bool
	at            time.Duration
	api           string
}
type Row struct {
	Scenario string  `json:"scenario"`
	API      string  `json:"api"`
	Variant  string  `json:"variant"`
	Round    int     `json:"round"`
	ID       int     `json:"id"`
	Cloud    bool    `json:"cloud"`
	Stream   bool    `json:"stream"`
	OK       bool    `json:"ok"`
	Status   int     `json:"status"`
	Expected int     `json:"expected_status"`
	E2E      float64 `json:"e2e_ms"`
	First    float64 `json:"first_ms"`
	Service  float64 `json:"service_ms"`
	Overhead float64 `json:"overhead_ms"`
	Dispatch float64 `json:"dispatch_ms"`
	E        string  `json:"error,omitempty"`
	Input    int     `json:"input_tokens"`
	Output   int     `json:"output_tokens"`
}
type event struct {
	ID                 int   `json:"fixture_id"`
	NS                 int64 `json:"service_ns"`
	Type, Delta, Error string
	Response           *event
	Output             []struct{ Content []struct{ Text string } }
	Data               []struct{ Embedding []float64 }
	Choices            []struct{ Delta, Message struct{ Content string } }
	Usage              *struct {
		Input      int `json:"prompt_tokens"`
		RespInput  int `json:"input_tokens"`
		RespOutput int `json:"output_tokens"`
		Output     int `json:"completion_tokens"`
		Total      int `json:"total_tokens"`
		Cost       *float64
		Currency   string `json:"cost_currency"`
	}
}

func ms(v time.Duration) float64 { return float64(v) / float64(time.Millisecond) }
func execute(client *http.Client, target string, t task, row *Row, when time.Time) error {
	model := "bench-local-model"
	if t.cloud {
		model = "bench-cloud-model"
	}
	obj := map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": t.Prompt()}}, "stream": t.stream}
	if t.api != "chat/completions" {
		obj = map[string]any{"model": model, "input": t.Prompt()}
		if t.api == "responses" {
			obj["stream"] = t.stream
			obj["store"] = false
		}
	}
	if row.Variant == "direct" && t.stream && t.api == "chat/completions" {
		obj["stream_options"] = map[string]bool{"include_usage": true}
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", target+"/v1/"+t.api, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	cred := "lg-bench-gw-0000"
	if row.Variant == "direct" && t.cloud {
		cred = "bench-upstream-key"
	}
	req.Header.Set("Authorization", "Bearer "+cred)
	time.Sleep(time.Until(when))
	start := time.Now()
	row.Dispatch = ms(start.Sub(when))
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	row.Status = res.StatusCode
	var last event
	var end time.Time
	size := 0
	if t.stream && res.StatusCode == 200 {
		rd := bufio.NewScanner(res.Body)
		rd.Buffer(make([]byte, 8192), 1<<20)
		done := false
		for rd.Scan() {
			line := rd.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			v := strings.TrimPrefix(line, "data: ")
			if v == "[DONE]" {
				done = true
				continue
			}
			var chunk event
			if err := json.Unmarshal([]byte(v), &chunk); err != nil {
				return err
			}
			if chunk.ID != t.ID {
				return fmt.Errorf("wrong stream id")
			}
			if t.api == "responses" {
				switch chunk.Type {
				case "response.output_text.delta":
					if chunk.Delta != "" && row.First == 0 {
						row.First = ms(time.Since(start))
					}
					size += len(chunk.Delta)
				case "response.completed":
					if chunk.Response == nil || chunk.Response.Usage == nil {
						return fmt.Errorf("missing terminal Responses usage")
					}
					chunk.Usage = chunk.Response.Usage
					done = true
				}
			}
			for _, c := range chunk.Choices {
				if c.Delta.Content != "" {
					if row.First == 0 {
						row.First = ms(time.Since(start))
					}
					size += len(c.Delta.Content)
				}
			}
			if chunk.Usage != nil {
				last = chunk
			}
		}
		end = time.Now()
		if err := rd.Err(); err != nil {
			return err
		}
		if !done {
			return fmt.Errorf("missing terminal event")
		}
	} else {
		raw, err := io.ReadAll(res.Body)
		end = time.Now()
		row.First = ms(end.Sub(start))
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &last); err != nil {
			return fmt.Errorf("invalid response: status %d", res.StatusCode)
		}
		for _, o := range last.Output {
			for _, c := range o.Content {
				size += len(c.Text)
			}
		}
		if t.api == "embeddings" && res.StatusCode == 200 {
			if len(last.Data) != 1 || len(last.Data[0].Embedding) != 1536 {
				return fmt.Errorf("wrong embedding shape")
			}
			for i, x := range last.Data[0].Embedding {
				if x != float64(i%37)/37 {
					return fmt.Errorf("wrong embedding value")
				}
			}
		}
		for _, c := range last.Choices {
			size += len(c.Message.Content)
		}
	}
	row.E2E = ms(end.Sub(start))
	row.Service = float64(last.NS) / 1e6
	row.Overhead = row.E2E - row.Service
	if row.Status != row.Expected || last.ID != t.ID || last.NS <= 0 {
		return fmt.Errorf("response mismatch: expected %d for id %d, got %d for id %d", row.Expected, t.ID, row.Status, last.ID)
	}
	if t.Fail {
		if last.Error != "modeled upstream failure" {
			return fmt.Errorf("unexpected upstream failure")
		}
		return nil
	}
	u := last.Usage
	if u != nil && t.api == "responses" {
		u.Input = u.RespInput
		u.Output = u.RespOutput
	}
	if u == nil || u.Input != t.Input || u.Output != t.Output || u.Total != t.Input+t.Output || size != 4*t.Output {
		return fmt.Errorf("usage/content mismatch")
	}
	if t.cloud && row.Variant != "direct" {
		cost := float64(t.Input*20+t.Output*120) / 1e8
		if u.Cost == nil || *u.Cost != cost || u.Currency != "USD" {
			return fmt.Errorf("response cost mismatch: expected %.8f, got %v", cost, u.Cost)
		}
	}
	return nil
}
func main() {
	variant := flag.String("variant", "java", "java, go or direct")
	scenario := flag.String("scenario", "peak", "output label")
	window := flag.String("window", "peak", "histogram window")
	round := flag.Int("round", 1, "paired repetition")
	speed := flag.Float64("arrival-speed", 1, "arrival clock multiplier")
	service := flag.Float64("service-factor", 1, "service time multiplier")
	copyCount := flag.Int("copies", 1, "multiplicity")
	stream := flag.Float64("stream-fraction", 0.2, "synthetic streaming share")
	mix := flag.String("api-mix", "chat", "chat or edge (sampled endpoint proportions)")
	flag.Parse()
	if *mix != "edge" && *mix != "chat" {
		log.Fatal("unknown API mix")
	}
	ports := map[string]string{"java": "28081", "go": "28082", "direct": "29100"}
	port, ok := ports[*variant]
	if !ok {
		log.Fatal("unknown variant")
	}
	if *speed <= 0 || *service < 0 || *copyCount < 1 || *stream < 0 || *stream > 1 {
		log.Fatal("invalid workload arguments")
	}
	raw, err := os.ReadFile("results/windows.json")
	if err != nil {
		log.Fatal(err)
	}
	var bins []Bin
	if err = json.Unmarshal(raw, &bins); err != nil {
		log.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1301))
	var tasks []task
	for _, b := range bins {
		if b.Label != *window {
			continue
		}
		for i := 0; i < b.N*(*copyCount); i++ {
			s := fixture.Spec{ID: len(tasks) + 1, Input: b.Input, Output: b.Output, Fail: b.Success == nil || !*b.Success, HoldMS: int(float64(b.Hold) * (*service)), FirstMS: int(float64(min(b.First, b.Hold)) * (*service))}
			tasks = append(tasks, task{s, b.Cloud, rng.Float64() < *stream, time.Duration((float64(b.Sec) + rng.Float64()) / (*speed) * 1e9), "chat/completions"})
		}
	}
	if len(tasks) == 0 {
		log.Fatal("empty workload")
	}
	if *mix == "edge" {
		assignSurfaces(tasks, *window)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].at < tasks[j].at })
	client := &http.Client{Transport: &http.Transport{MaxIdleConns: 1024, MaxIdleConnsPerHost: 1024, DisableCompression: true}, Timeout: 12 * time.Minute}
	var wg sync.WaitGroup
	var mu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	failures := 0
	start := time.Now().Add(100 * time.Millisecond)
	for _, t := range tasks {
		wg.Add(1)
		go func(t task) {
			defer wg.Done()
			want := t.Status()
			row := Row{API: t.api, Scenario: *scenario, Variant: *variant, Round: *round, ID: t.ID, Cloud: t.cloud, Stream: t.stream, Input: t.Input, Output: t.Output, Expected: want}
			err := execute(client, "http://127.0.0.1:"+port, t, &row, start.Add(t.at))
			row.OK = err == nil
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				row.E = err.Error()
				failures++
			}
			if err := enc.Encode(row); err != nil {
				log.Fatal(err)
			}
		}(t)
	}
	wg.Wait()
	if failures > 0 {
		log.Fatalf("%d/%d response checks failed", failures, len(tasks))
	}
}

// Shuffling keeps known marginal shares without claiming a request-level join
// between access log completions and database arrivals.
func assignSurfaces(tasks []task, window string) {
	chat, emb, total := 53, 99, 519
	switch window {
	case "p95":
		chat, emb, total = 0, 0, 46
	case "p99":
		chat, emb, total = 90, 0, 98
	case "peak":
		chat, emb, total = 336, 0, 341
	}
	order := rand.New(rand.NewSource(20261130)).Perm(len(tasks))
	chatN := (len(tasks)*chat + total/2) / total
	embN := (len(tasks)*emb + total/2) / total
	for j, i := range order {
		switch {
		case j < chatN:
			tasks[i].api = "chat/completions"
		case j < chatN+embN:
			tasks[i].api = "embeddings"
			tasks[i].stream = false
			tasks[i].Output = 0
		default:
			tasks[i].api = "responses"
		}
		tasks[i].FailHTTP = 429
	}
}
