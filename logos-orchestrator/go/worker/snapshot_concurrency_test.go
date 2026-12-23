package worker

import (
	"encoding/json"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestConcurrentSnapshotsExpireAndRecoverOnHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ttl = 30 * time.Second
		r := NewRegistry(ttl)
		s := snapshotSession(t, r, "fixture")
		push := func(label string) {
			t.Helper()
			status := Frame{
				Type:         "status",
				Capabilities: []string{label},
				Runtime:      map[string]json.RawMessage{"version": json.RawMessage(label)},
			}
			if err := r.receive(s, status); err != nil {
				t.Fatal(err)
			}
		}
		push("1")
		before, err := r.Snapshot(s.Provider)
		if err != nil {
			t.Fatal(err)
		}
		var readers sync.WaitGroup
		for range 8 {
			readers.Go(func() {
				for range 32 {
					current, err := r.Snapshot(s.Provider)
					if err != nil || len(current.Capabilities) != 1 || current.Capabilities[0] != string(current.Runtime["version"]) {
						t.Errorf("inconsistent status during update: %v", err)
						return
					}
				}
			})
		}
		for range 16 {
			push("2")
			push("3")
		}
		readers.Wait()
		if string(before.Runtime["version"]) != "1" || before.Capabilities[0] != "1" {
			t.Fatal("previous snapshot changed")
		}
		time.Sleep(ttl)
		if _, err := r.Snapshot(s.Provider); err != nil {
			t.Fatal("expired at the inclusive boundary", err)
		}
		time.Sleep(time.Nanosecond)
		if _, err := r.Snapshot(s.Provider); err != ErrStale {
			t.Fatal("read extended heartbeat validity", err)
		}
		if err := r.receive(s, Frame{Type: "heartbeat"}); err != nil {
			t.Fatal(err)
		}
		current, err := r.Snapshot(s.Provider)
		if err != nil || string(current.Runtime["version"]) != "3" || !current.Heartbeat.Equal(time.Now()) {
			t.Fatal("heartbeat did not restore the latest status", err)
		}
	})
}
