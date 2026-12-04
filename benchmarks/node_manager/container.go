// Run inside either node-manager image. Use only its published CLI and private
// tmpfs for deployment state; no Docker socket or network is required.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type result struct {
	Unit    string    `json:"unit"`
	P50     float64   `json:"p50"`
	P95     float64   `json:"p95"`
	Samples []float64 `json:"samples"`
}

func daemonMetrics(env []string, root, exe string) (milliseconds float64, rssKiB float64, err error) {
	cmd := exec.Command(exe, "run")
	cmd.Env = env
	start := time.Now()
	if err = cmd.Start(); err != nil {
		return
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		if waitErr := cmd.Wait(); err == nil {
			err = waitErr
		}
	}()
	for {
		if _, readErr := os.Stat(filepath.Join(root, "state", "heartbeat")); readErr == nil {
			break
		}
		if time.Since(start) > 10*time.Second {
			return 0, 0, errors.New("daemon never wrote a heartbeat")
		}
		time.Sleep(500 * time.Microsecond)
	}
	milliseconds = float64(time.Since(start)) / float64(time.Millisecond)
	// Give both implementations time to finish their startup and enter the idle poll loop.
	time.Sleep(250 * time.Millisecond)
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", cmd.Process.Pid))
	if err != nil {
		return
	}
	for _, row := range strings.Split(string(status), "\n") {
		if fields := strings.Fields(row); len(fields) == 3 && fields[0] == "VmRSS:" {
			rssKiB, err = strconv.ParseFloat(fields[1], 64)
			return
		}
	}
	return 0, 0, errors.New("Linux did not report VmRSS")
}

func round(root, exe string) (map[string]float64, error) {
	dir, err := os.MkdirTemp(root, "round-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	env := []string{"PATH=" + root + ":" + os.Getenv("PATH"), "HOME=" + dir, "NODE_MANAGER_KIND=core", "NODE_MANAGER_LOG_LEVEL=ERROR", "NODE_MANAGER_PROJECT_DIR=" + dir, "NODE_MANAGER_STATE_DIR=" + filepath.Join(dir, "state")}
	start, rss, err := daemonMetrics(env, dir, exe)
	if err != nil {
		return nil, err
	}
	values := map[string]float64{"daemon_first_heartbeat": start, "daemon_idle_rss": rss}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"submit", []string{"deploy", "--id", "measure", "--tag", "test"}},
		{"status", []string{"status", "measure", "--json"}},
		{"ping", []string{"ping"}},
	} {
		cmd := exec.Command(exe, tc.args...)
		cmd.Env = env
		start := time.Now()
		out, err := cmd.Output()
		values[tc.name] = float64(time.Since(start)) / float64(time.Millisecond)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tc.name, err)
		}
		if tc.name == "status" {
			var record struct{ ID, Tag, Phase string }
			if err = json.Unmarshal(out, &record); err != nil || record.ID != "measure" || record.Tag != "test" || record.Phase != "queued" {
				return nil, fmt.Errorf("unexpected status: %s", out)
			}
		}
	}
	return values, nil
}

func replay(rounds int, label string) error {
	if rounds < 2 {
		return errors.New("need at least two measured rounds")
	}
	exe, err := exec.LookPath("node-manager")
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp("", "node-manager-measure-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	err = os.WriteFile(filepath.Join(root, "docker"), []byte("#!/bin/sh\ncase \"$1\" in version|compose) echo fixture ;; *) exit 2 ;; esac\n"), 0755)
	if err != nil {
		return err
	}
	metrics := map[string]result{}
	for i := -2; i < rounds; i++ {
		values, err := round(root, exe)
		if err != nil {
			return err
		}
		if i < 0 {
			continue
		}
		for name, value := range values {
			row := metrics[name]
			row.Samples = append(row.Samples, math.Round(value*1000)/1000)
			metrics[name] = row
		}
	}
	for name, res := range metrics {
		sorted := slices.Clone(res.Samples)
		slices.Sort(sorted)
		res.P50 = (sorted[(rounds-1)/2] + sorted[rounds/2]) / 2
		res.P95 = sorted[int(math.Ceil(float64(rounds)*0.95))-1]
		res.Unit = "ms"
		if name == "daemon_idle_rss" {
			res.Unit = "KiB"
		}
		metrics[name] = res
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"runtime": label, "platform": runtime.GOOS + "/" + runtime.GOARCH, "rounds": rounds, "metrics": metrics})
}

func main() {
	rounds := flag.Int("rounds", 25, "number of measured rounds after two warmup rounds")
	label := flag.String("runtime", "", "runtime under test")
	flag.Parse()
	if err := replay(*rounds, *label); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
