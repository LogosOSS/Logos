package worker

import (
	"encoding/json"
	"testing"
	"testing/synctest"

	"github.com/coder/websocket/wsjson"
)

func TestManualDrainReplacement(t *testing.T) {
	for _, name := range []string{"confirmed", "reserved", "incomplete", "rollback"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.r.coldApply = true
				p.s.actions["apply_lanes"] = true
				p.data["host_memory"].(map[string]any)["available_mb"] = 2000
				other := map[string]any{"lane_id": "other", "model": "second", "runtime_state": "loaded", "lane_config": map[string]any{"model": "second", "gpu_devices": "1"}}
				if name == "incomplete" {
					delete(other, "lane_config")
				}
				p.data["lanes"] = append(p.data["lanes"].([]any), other)
				if name == "reserved" {
					p.r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "second"})
				}
				p.start()
				if name == "incomplete" || name == "reserved" {
					p.check(502, "", "")
					if len(p.store.events) != 0 {
						t.Fatal("unload began for an invalid replacement")
					}
					return
				}
				var msg operatorCommand
				if err := wsjson.Read(p.ctx, p.peer, &msg); err != nil || msg.Action != "apply_lanes" {
					t.Fatal(msg, err)
				}
				rows, ok := msg.Params["lanes"].([]any)
				if !ok || len(rows) != 1 {
					t.Fatal(msg)
				}
				saved, ok := rows[0].(map[string]any)
				if !ok || saved["lane_id"] != "other" || saved["model"] != "second" || saved["gpu_devices"] != "1" {
					t.Fatal(msg)
				}
				mark := <-p.store.events
				if !mark.add {
					t.Fatal(mark)
				}
				if name == "rollback" {
					err := p.r.receive(p.s, Frame{Type: "command_result", ID: msg.ID, Success: true, Result: json.RawMessage(`{"success":false,"rolled_back":true}`)})
					if err != nil {
						t.Fatal(err)
					}
					p.check(502, "", "")
					if len(p.store.events) != 1 || <-p.store.events != (unloadEvent{stamp: mark.stamp}) {
						t.Fatal("refusal did not repair the restore record")
					}
					return
				}
				p.ack(msg)
				p.data["lanes"] = []any{other}
				p.report()
				p.check(200, "unloaded", "host RAM")
			})
		})
	}
}
