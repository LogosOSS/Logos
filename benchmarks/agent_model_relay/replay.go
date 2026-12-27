// The same executable acts as the synthetic HTTPS core and the session client.
// It uses only isolated benchmark credentials and sends no production traffic.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const workerKey = "benchmark-only-worker-key-00000000000000"
const installation = "00000000-0000-4000-8000-000000000001"
const grant = "Bearer AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func endpoint(mode string) string {
	if mode == "cloud" {
		return "messages"
	}
	return "chat/completions"
}

func payload(id int) string {
	return fmt.Sprintf(`{"id":%d,"stream":%t,"input":"%s"}`, id, id%2 == 0, strings.Repeat("x", 1024))
}

func parts(id int) (string, string, string) {
	if id%2 == 0 {
		return fmt.Sprintf("data: %d\n\n", id), "data: [DONE]\n\n", "text/event-stream"
	}
	return fmt.Sprintf(`{"id":%d,"output":"complete"}`, id), "", "application/json"
}

func serve(egress bool) error {
	// In the untimed streaming probe the reader releases the final event only
	// after it has consumed the first one through the real relay.
	release := make(chan struct{})
	mux := http.NewServeMux()
	if egress {
		registerEgress(mux)
		if path := os.Getenv("BENCH_GRANT_SOCKET"); path != "" {
			go func() { log.Fatal(servePolicy(path)) }()
		}
		go func() { log.Fatal(serveTransfer()) }()
	}
	mux.HandleFunc("POST /release", func(w http.ResponseWriter, r *http.Request) {
		select {
		case release <- struct{}{}:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST /api/agent/worker/v1/model/{mode}/v1/{endpoint...}", func(w http.ResponseWriter, r *http.Request) {
		mode := r.PathValue("mode")
		id, err := strconv.Atoi(r.URL.Query().Get("id"))
		body, readErr := io.ReadAll(r.Body)
		headers := r.Header
		if err != nil || readErr != nil || (mode != "cloud" && mode != "local") ||
			r.PathValue("endpoint") != endpoint(mode) || string(body) != payload(id) ||
			headers.Get("Authorization") != "Bearer "+workerKey || headers.Get("X-Logos-Worker") != "fixture" ||
			headers.Get("X-Logos-Environment") != "test" || headers.Get("X-Logos-Installation") != installation ||
			net.ParseIP(headers.Get("X-Logos-Worker-Address")) == nil ||
			headers.Get("Anthropic-Version") != "2023-06-01" || headers.Get("Content-Type") != "application/json" ||
			(mode == "cloud" && headers.Get("X-Logos-Session-Grant") != grant) ||
			(mode == "local" && headers.Get("X-Logos-Session-Grant") != "") {
			http.Error(w, "unexpected model request", http.StatusBadRequest)
			return
		}
		first, last, mime := parts(id)
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Request-ID", strconv.Itoa(id))
		fmt.Fprint(w, first)
		if last == "" {
			return
		}
		w.(http.Flusher).Flush()
		if id == -2 {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Second):
				return
			}
		} else {
			time.Sleep(3 * time.Millisecond)
		}
		fmt.Fprint(w, last)
	})
	// HTTP/1.1 on both arms so the relay implementation is the only variable.
	server := &http.Server{Addr: ":8443", Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	server.Protocols = &http.Protocols{}
	server.Protocols.SetHTTP1(true)
	return server.ListenAndServeTLS("/data/cert.pem", "/data/key.pem")
}

type sample struct {
	ID       int             `json:"id"`
	FirstUS  int64           `json:"first_us"`
	TotalUS  int64           `json:"total_us"`
	Transfer *transferTiming `json:"transfer,omitempty"`
	tunnel   string
}

func request(client *http.Client, mode string, id int) (sample, error) {
	var result sample
	req, err := http.NewRequest("POST", "http://sandbox-model-listener/v1/"+endpoint(mode)+"?id="+strconv.Itoa(id), strings.NewReader(payload(id)))
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	if mode == "cloud" {
		req.Header.Set("Authorization", grant)
	}
	first, last, mime := parts(id)
	start := time.Now()
	res, err := client.Do(req)
	if err != nil {
		return result, err
	}
	defer res.Body.Close()
	event := make([]byte, len(first))
	_, err = io.ReadFull(res.Body, event)
	firstTime := time.Since(start)
	if err != nil || !bytes.Equal(event, []byte(first)) || res.StatusCode != 200 || res.Header.Get("Request-ID") != strconv.Itoa(id) || res.Header.Get("Content-Type") != mime {
		return result, fmt.Errorf("request %d: status %d, unexpected first bytes %q, read %v", id, res.StatusCode, event, err)
	}
	if id == -2 {
		res, err := client.Post("https://core:8443/release", "text/plain", nil)
		if err != nil {
			return result, err
		}
		res.Body.Close()
	}
	remaining, err := io.ReadAll(res.Body)
	if err != nil || string(remaining) != last {
		return result, fmt.Errorf("request %d: missing or incorrect response tail", id)
	}
	return sample{ID: id, FirstUS: firstTime.Microseconds(), TotalUS: time.Since(start).Microseconds()}, nil
}

func replay(mode, scenario string, requests, concurrency int, probe bool) error {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: concurrency}}
	if scenario == "transfer" {
		client = transferClient()
	}
	defer client.CloseIdleConnections()
	if probe {
		_, err := request(client, mode, -2)
		return err
	}
	results := make([]sample, requests)
	errors := make(chan error, concurrency)
	var group sync.WaitGroup
	start := time.Now()
	for worker := 0; worker < concurrency; worker++ {
		group.Go(func() {
			var data []byte
			sender := client
			if scenario == "transfer" || scenario == "transfer-independent" {
				data = make([]byte, len(block))
			}
			if scenario == "transfer-independent" {
				sender = transferClient()
				defer sender.CloseIdleConnections()
			}
			for id := worker; id < requests; id += concurrency {
				var err error
				switch scenario {
				case "transfer", "transfer-independent":
					results[id], err = transfer(sender, id, data, start)
				case "denied", "connect":
					results[id], err = connectRequest(scenario, id)
				default:
					results[id], err = request(client, mode, id)
				}
				if err != nil {
					errors <- err
					return
				}
			}
		})
	}
	group.Wait()
	duration := time.Since(start)
	close(errors)
	for err := range errors {
		return err
	}
	var counts []int
	if scenario == "transfer" || scenario == "transfer-independent" {
		byTunnel := make(map[string]int)
		for _, result := range results {
			byTunnel[result.tunnel]++
		}
		for _, count := range byTunnel {
			counts = append(counts, count)
		}
		slices.Sort(counts)
		expected := []int{requests}
		if scenario == "transfer-independent" {
			expected = make([]int, min(requests, concurrency))
			for worker := range expected {
				expected[worker] = (requests + concurrency - 1 - worker) / concurrency
			}
			slices.Sort(expected)
		}
		if !slices.Equal(counts, expected) {
			return fmt.Errorf("%s served %v objects per tunnel, wanted %v", scenario, counts, expected)
		}
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		ElapsedUS        int64    `json:"elapsed_us"`
		Samples          []sample `json:"samples"`
		ObjectsPerTunnel []int    `json:"objects_per_tunnel,omitempty"`
	}{duration.Microseconds(), results, counts})
}

func main() {
	mode := flag.String("mode", "local", "local or cloud")
	requests := flag.Int("requests", 160, "total requests")
	concurrency := flag.Int("concurrency", 1, "concurrent clients")
	probe := flag.Bool("probe", false, "verify delivery of the first streaming event")
	server := flag.Bool("server", false, "serve the HTTPS fixture")
	health := flag.Bool("ready", false, "verify HTTP readiness")
	scenario := flag.String("scenario", "", "model replay (empty), or egress denied/connect/transfer")
	flag.Parse()
	var err error
	if *health && *mode == "egress" {
		conn, connectErr := net.DialTimeout("tcp", "127.0.0.1:3128", time.Second)
		err = connectErr
		if conn != nil {
			conn.Close()
		}
	} else if *health {
		client := &http.Client{Timeout: time.Second}
		resp, getErr := client.Get("http://sandbox-model-listener/healthz")
		if getErr != nil {
			err = getErr
		} else {
			defer resp.Body.Close()
			var status struct {
				OK bool `json:"ok"`
			}
			if json.NewDecoder(resp.Body).Decode(&status) != nil || resp.StatusCode != 200 || !status.OK {
				err = fmt.Errorf("unhealthy HTTP listener: %d", resp.StatusCode)
			}
		}
	} else if *server {
		err = serve(*mode == "egress")
	} else {
		err = replay(*mode, *scenario, *requests, *concurrency, *probe)
	}
	if err != nil {
		log.Fatal(err)
	}
}
