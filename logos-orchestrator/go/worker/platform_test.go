package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type platformRecorder struct {
	writes []string
	fail   bool
}

func (p *platformRecorder) SetPlatform(_ context.Context, _ int64, platform string) error {
	if p.fail {
		return errors.New("database down")
	}
	p.writes = append(p.writes, platform)
	return nil
}

func runtimeWithMode(mode string) map[string]json.RawMessage {
	return map[string]json.RawMessage{"devices": json.RawMessage(`{"mode":"` + mode + `"}`)}
}

func TestPlatformComesFromTheDeviceMode(t *testing.T) {
	for mode, want := range map[string]string{"nvidia": "cuda", "metal": "metal", "derived": "", "none": "", "": "", "rocm": ""} {
		if got := platformOf(runtimeWithMode(mode)); got != want {
			t.Fatal(mode, got, want)
		}
	}
	if platformOf(nil) != "" || platformOf(map[string]json.RawMessage{"devices": json.RawMessage(`[`)}) != "" {
		t.Fatal("a missing or broken report gives no platform")
	}
	if platformFor(runtimeWithMode("metal"), "cuda") != "metal" || platformFor(nil, "cuda") != "cuda" || platformFor(nil, "") != nil {
		t.Fatal("the live report wins, then the stored value")
	}
}

func TestPlatformIsStoredOnceForEachChange(t *testing.T) {
	r := NewRegistry(time.Minute)
	rec := &platformRecorder{}
	r.Platforms = rec
	s := &session{Snapshot: Snapshot{Provider: 7}, life: context.Background()}
	r.sessions[7] = s

	for _, mode := range []string{"", "derived", "nvidia", "nvidia", "none", "nvidia", "metal", "metal"} {
		s.Runtime = runtimeWithMode(mode)
		r.persistPlatform(s)
	}
	if strings.Join(rec.writes, ",") != "cuda,metal" {
		t.Fatal(rec.writes)
	}

	rec.fail = true
	s.Runtime = runtimeWithMode("nvidia")
	r.persistPlatform(s)
	rec.fail = false
	r.persistPlatform(s)
	if strings.Join(rec.writes, ",") != "cuda,metal,cuda" {
		t.Fatal("a failed write is tried again", rec.writes)
	}

	r.sessions[7] = &session{}
	s.Runtime = runtimeWithMode("metal")
	r.persistPlatform(s)
	if len(rec.writes) != 3 {
		t.Fatal("a replaced session stores nothing", rec.writes)
	}
}

type platformFixture struct {
	*laneOpsFixture
	platform string
}

func (f platformFixture) Platform(context.Context, int64) (string, error) { return f.platform, nil }

func TestStoredPlatformRefusesMetalSettingsForAnOfflineCUDANode(t *testing.T) {
	r := NewRegistry(time.Minute)
	body := `{"provider_id":7,"settings":{"memory_fraction":0.8},"expected_revision":0}`
	for platform, refused := range map[string]bool{"cuda": true, "metal": false, "": false} {
		call := operatorRequest(context.Background(), Operations{Registry: r, Store: platformFixture{&laneOpsFixture{}, platform}, Secret: "ops"})
		w := call("node_settings/replace", body)
		if got := w.Code == 400 && strings.Contains(w.Body.String(), "only a Metal worker"); got != refused {
			t.Fatal(platform, w.Code, w.Body)
		}
	}
}
