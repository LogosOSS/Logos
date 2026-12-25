// Command worker-compat accepts the fixed argv of previously installed worker
// Compose files while the deployer updates its manifests.
package main

import (
	"fmt"
	"os"
	"slices"
	"syscall"
)

func target(args []string) (string, []string) {
	const relay = "/usr/local/bin/logos-model-relay"
	const worker = "/usr/local/bin/logos-agent-worker"
	switch {
	case slices.Equal(args, []string{"-m", "app.worker"}):
		return worker, nil
	case slices.Equal(args, []string{"-m", "app.worker", "--healthcheck"}):
		return worker, []string{"--healthcheck"}
	case len(args) == 3 && args[0] == "-m" && args[1] == "app.worker_model" && (args[2] == "local" || args[2] == "cloud"):
		return relay, args[2:]
	case slices.Equal(args, []string{"-m", "app.egress_proxy", "--worker"}):
		return relay, []string{"egress"}
	case slices.Equal(args, []string{"-c", "import socket; socket.create_connection(('127.0.0.1', 3128), 3).close()"}):
		return relay, []string{"egress-healthcheck"}
	case slices.Equal(args, []string{"-c", "import urllib.request; urllib.request.urlopen('http://sandbox-model-listener/healthz', timeout=3).close()"}):
		return relay, []string{"healthcheck"}
	}
	return "", nil
}
func main() {
	path, args := target(os.Args[1:])
	if path == "" {
		fmt.Fprintln(os.Stderr, "unsupported legacy worker command")
		os.Exit(2)
	}
	if err := syscall.Exec(path, append([]string{path}, args...), os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
