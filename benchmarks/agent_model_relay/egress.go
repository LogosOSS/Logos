package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// The egress fixture has only a loopback interface in a Docker network=none namespace.
// The address lives on that loopback so no packets leave the benchmark.
const fixtureAddress = "93.184.216.34"
const sessionToken = "synthetic-session-only"

var block = bytes.Repeat([]byte("abcd1234"), 64*1024)

func registerEgress(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/agent/worker/v1/store/egress_grant", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Session int `json:"session_id"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Session <= 0 ||
			r.Header.Get("Authorization") != "Bearer "+workerKey || r.Header.Get("X-Logos-Worker") != "fixture" ||
			r.Header.Get("X-Logos-Environment") != "test" || r.Header.Get("X-Logos-Installation") != installation {
			http.Error(w, "unexpected grant request", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"status":"running","token_hash":"%x","hosts":["%s"]}`, sha256.Sum256([]byte(sessionToken)), fixtureAddress)
	})
}

// The synthetic runner uses the deployed one-session, digest-authenticated socket protocol.
func servePolicy(path string) error {
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err = os.Chown(path, 0, 65534); err != nil {
		return err
	}
	if err = os.Chmod(path, 0660); err != nil {
		return err
	}
	expected := fmt.Sprintf("%x", sha256.Sum256([]byte(sessionToken)))
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			line, err := bufio.NewReaderSize(conn, 128).ReadSlice('\n')
			raw, digest, ok := strings.Cut(strings.TrimSuffix(string(line), "\n"), " ")
			id, parseErr := strconv.Atoi(raw)
			if err != nil || !ok || parseErr != nil || id <= 0 || digest != expected {
				fmt.Fprintln(conn, "null")
				return
			}
			fmt.Fprintf(conn, `{"hosts":["%s"],"unrestricted":false}`+"\n", fixtureAddress)
		}()
	}
}

func serveTransfer() error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /object/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-ID", r.PathValue("id"))
		w.Header().Set("Tunnel-ID", r.RemoteAddr)
		w.Write(block)
	})
	return http.ListenAndServeTLS(fixtureAddress+":443", "/data/cert.pem", "/data/key.pem", mux)
}

func basic(id int) string {
	user := fmt.Sprintf("session-%d:%s", id, sessionToken)
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user))
}

// A fresh session ID on every admitted CONNECT requires a real grant lookup
// over HTTPS. The denied case tests both an unauthenticated and an unlisted request.
func connectRequest(scenario string, id int) (sample, error) {
	target, status := fixtureAddress, 200
	header := "Proxy-Authorization: " + basic(2000+id) + "\r\n"
	if scenario == "denied" {
		if id%2 == 0 {
			status, header = 407, ""
		} else {
			status, target = 403, "unlisted.invalid"
			header = "Proxy-Authorization: " + basic(1000+id) + "\r\n"
		}
	}
	start := time.Now()
	conn, err := net.DialTimeout("tcp", "127.0.0.1:3128", 5*time.Second)
	if err != nil {
		return sample{}, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	_, err = fmt.Fprintf(conn, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n%s\r\n", target, target, header)
	if err != nil {
		return sample{}, err
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: "CONNECT"})
	if err != nil {
		return sample{}, err
	}
	defer response.Body.Close()
	defer conn.Close()
	if response.StatusCode != status {
		return sample{}, fmt.Errorf("CONNECT %d got %d, want %d", id, response.StatusCode, status)
	}
	if status != 200 {
		if _, err = io.Copy(io.Discard, response.Body); err != nil {
			return sample{}, err
		}
	}
	elapsed := time.Since(start).Microseconds()
	return sample{ID: id, FirstUS: elapsed, TotalUS: elapsed}, nil
}

func transferClient() *http.Client {
	proxy, err := url.Parse("http://session-999:" + sessionToken + "@127.0.0.1:3128")
	if err != nil {
		panic(err)
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxy), MaxConnsPerHost: 1}}
}

// StartUS is relative to the replay start. The other times are cumulative
// from this request's start so overlapping streams can be correlated.
type transferTiming struct {
	StartUS    int64 `json:"start_us"`
	HeadersUS  int64 `json:"headers_us"`
	FilledUS   int64 `json:"filled_us"`
	EOFUS      int64 `json:"eof_us"`
	FirstBytes int   `json:"first_bytes"`
	Reads      int   `json:"reads"`
}

// Observe the existing reads without changing the buffer sizes or adding
// a separate one-byte read to the HTTP/2 flow-control path.
type transferBody struct {
	io.Reader
	first             time.Time
	firstBytes, reads int
}

func (r *transferBody) Read(buf []byte) (int, error) {
	n, err := r.Reader.Read(buf)
	if n > 0 {
		if r.reads == 0 {
			r.first = time.Now()
			r.firstBytes = n
		}
		r.reads++
	}
	return n, err
}

func transfer(client *http.Client, id int, data []byte, replayStart time.Time) (sample, error) {
	start := time.Now()
	res, err := client.Get("https://" + fixtureAddress + "/object/" + strconv.Itoa(id))
	if err != nil {
		return sample{}, err
	}
	defer res.Body.Close()
	headers := time.Since(start)
	body := transferBody{Reader: res.Body}
	n, err := io.ReadFull(&body, data)
	filled := time.Since(start)
	var extra [1]byte
	tail, end := res.Body.Read(extra[:])
	eof := time.Since(start)
	if err != nil || n != len(data) || tail != 0 || end != io.EOF || res.StatusCode != 200 || !bytes.Equal(data, block) || res.Header.Get("Request-ID") != strconv.Itoa(id) {
		return sample{}, fmt.Errorf("incorrect object %d, status %d, bytes %d", id, res.StatusCode, len(data))
	}
	elapsed := time.Since(start).Microseconds()
	tunnel := res.Header.Get("Tunnel-ID")
	if tunnel == "" || res.ProtoMajor != 2 {
		return sample{}, fmt.Errorf("object %d used HTTP/%d on tunnel %q", id, res.ProtoMajor, tunnel)
	}
	return sample{
		ID:      id,
		FirstUS: body.first.Sub(start).Microseconds(),
		TotalUS: elapsed,
		tunnel:  tunnel,
		Transfer: &transferTiming{
			StartUS:    start.Sub(replayStart).Microseconds(),
			HeadersUS:  headers.Microseconds(),
			FilledUS:   filled.Microseconds(),
			EOFUS:      eof.Microseconds(),
			FirstBytes: body.firstBytes,
			Reads:      body.reads,
		},
	}, nil
}
