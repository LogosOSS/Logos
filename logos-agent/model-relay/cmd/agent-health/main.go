// agent-health is the Docker probe for the Core agent API and its dedicated worker.
package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

func workerHealth(path string, now time.Time) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if age := now.Sub(info.ModTime()); age < 0 || age >= 30*time.Second {
		return errors.New("worker heartbeat is stale")
	}
	return nil
}

func apiHealth(url string) error {
	client := &http.Client{Transport: &http.Transport{}, Timeout: 4 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("agent API returned %s", response.Status)
	}
	return nil
}

func run(args []string) error {
	if len(args) == 1 {
		switch args[0] {
		case "worker":
			return workerHealth("/run/logos-agent-worker/heartbeat", time.Now())
		case "core":
			return apiHealth("http://127.0.0.1:8082/health")
		}
	}
	return errors.New("usage: agent-health worker|core")
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
