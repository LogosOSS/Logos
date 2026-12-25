package main

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A failing CLI can exit before the command deadline, leaving its plugin
// writing to inherited pipes. The caller must be able to retry safely.
func TestDockerPluginCannotOutliveAnEarlyCLIExit(t *testing.T) {
	for _, status := range []string{"0", "1"} {
		t.Run(status, func(t *testing.T) {
			root := fakeDocker(t, `
 (trap '' TERM; echo started; sleep 1; : > "$NODE_MANAGER_PROJECT_DIR/late") &
 exit `+status)
			ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
			defer cancel()
			cmd := dockerCommand("compose")
			cmd.WaitDelay = 100 * time.Millisecond
			stdout, _, err := runDocker(ctx, cmd, 250*time.Millisecond)
			if stdout != "started\n" || err == nil {
				t.Fatal(stdout, err)
			}
			if status == "0" && !errors.Is(err, exec.ErrWaitDelay) {
				t.Fatal(err)
			}
			time.Sleep(1100 * time.Millisecond)
			if fileExists(filepath.Join(root, "late")) {
				t.Fatal("the plugin kept running after the CLI exited", err)
			}
		})
	}
}
