package main

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDockerVersionsAreIndependent(t *testing.T) {
	for _, tc := range []struct{ name, failed, want string }{
		{"both available", "", "engine 1.2.3 (API 1.4), compose 2.40.3"},
		{"engine unavailable", "version", "engine unavailable, compose 2.40.3"},
		{"compose unavailable", "compose", "engine 1.2.3 (API 1.4), compose unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDocker(t, `
if test "$1" = "$FAILED"; then echo 'private fixture error' >&2;exit 1;fi
case "$*" in
 'version --format {{.Server.Version}} (API {{.Server.APIVersion}})') echo '1.2.3 (API 1.4)' ;;
 'compose version --short') echo '2.40.3' ;;
 *) exit 2 ;;
esac`)
			t.Setenv("FAILED", tc.failed)
			if got := dockerVersions(t.Context()); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if got := dockerVersions(ctx); got != "engine unavailable, compose unavailable" {
				t.Error(got)
			}
		})
	}
}

func TestVersionProbesRunOnceOnAnIdleManager(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := offlineDaemon(t)
		stop := startDaemonLoop(t)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		stop()
		trace := f.read(t, "trace")
		for _, probe := range []string{"version --format", "compose version --short"} {
			if strings.Count(trace, probe) != 1 {
				t.Errorf("want one %s in %q", probe, trace)
			}
		}
	})
}
