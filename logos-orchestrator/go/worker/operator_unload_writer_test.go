package worker

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket/wsjson"
)

func (p *drainProbe) shortUnload() {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.ctx, 2*time.Second)
	p.t.Cleanup(cancel)
	p.ctx = ctx
	p.lane()["sleep_state"] = "unsupported"
	p.start()
}

func (p *drainProbe) checkUnloadRollback() {
	p.t.Helper()
	synctest.Wait()
	if len(p.store.events) != 2 {
		p.t.Fatalf("expected one attempt and its rollback, got %d events", len(p.store.events))
	}
	add, undo := <-p.store.events, <-p.store.events
	if !add.add || undo.add || add.stamp != undo.stamp {
		p.t.Fatal(add, undo)
	}
}

func TestQueuedUnloadStopsBeforeWrite(t *testing.T) {
	for _, name := range []string{"delete_lane", "apply_lanes", "reservation"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.r.coldApply = name == "apply_lanes"
				p.s.actions["apply_lanes"] = true
				p.s.writing <- struct{}{}
				p.shortUnload()
				if name == "reservation" {
					p.r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "resident"})
					<-p.s.writing
				} else {
					time.Sleep(3 * time.Second)
				}
				synctest.Wait()
				if name != "reservation" {
					<-p.s.writing
				}
				p.check(502, "", "")
				p.checkUnloadRollback()
			})
		})
	}
}

// With the writer acquired, the in-memory socket blocks on its peer.
// The caller's deadline cannot determine whether the write took effect.
func TestUnloadWriterOutlivesCaller(t *testing.T) {
	for _, name := range []string{"late refusal", "late success", "interrupted write"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.shortUnload()
				time.Sleep(3 * time.Second)
				synctest.Wait()
				if w := <-p.done; w.Code != 502 || len(p.s.writing) != 1 || len(p.store.events) != 1 {
					t.Fatal("interrupted or rolled back a write in progress", w.Code)
				}
				if name == "interrupted write" {
					p.peer.CloseNow()
				} else {
					var msg operatorCommand
					if err := wsjson.Read(p.s.life, p.peer, &msg); err != nil || msg.Action != "delete_lane" {
						t.Fatal(msg, err)
					}
					if err := p.r.receive(p.s, Frame{Type: "command_result", ID: msg.ID, Success: name == "late success"}); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				if name == "late refusal" {
					p.checkUnloadRollback()
				} else if len(p.store.events) != 1 {
					t.Fatal("cleared the mark without a refusal")
				}
			})
		})
	}
}
