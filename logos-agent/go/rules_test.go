package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"logos.local/agent/prompts"
)

func TestShippedInstructionsMatchWorkspaceGuidance(t *testing.T) {
	d := defaultInstructions()
	if !d.HouseDefault || !d.NotesDefault || d.Notes != prompts.DefaultEnvironment() {
		t.Fatal("worker and operator defaults disagree")
	}
	if !strings.Contains(d.House, "Never merge a pull request") {
		t.Error("missing merge policy")
	}
	for _, detail := range []string{"issue or pull-request numbers in code comments", "docstrings, or test names"} {
		if strings.Contains(d.House, detail) {
			t.Errorf("house rules repeat repository convention %q", detail)
		}
	}
}

func TestTriggerAppendsOnlyNonemptyHouseRules(t *testing.T) {
	render := func(rules string) string {
		t.Helper()
		s, err := renderTrigger("issue", taskFields{Number: 1, Title: "Example"}, codingRepository{}, rules)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	plain := render("")
	if plain == "" || strings.TrimSpace(plain) != plain || render("   ") != plain || render("  Be brief. ") != plain+"\n\nBe brief." {
		t.Error("unexpected task or house rules")
	}
}

func TestInstructionReadFailureKeepsTheLastText(t *testing.T) {
	f := &instructionFixture{view: defaultInstructions()}
	f.view.House, f.view.HouseDefault = "Be brief.", false
	a := setup(t, f, "/unused")
	want := a.currentInstructions(t.Context(), false)
	if want != f.view || !want.NotesDefault {
		t.Fatal("failed to load partial override")
	}
	f.check = errors.New("unavailable")
	f.view = defaultInstructions()
	a.instructionCache.expires = time.Time{}
	if got := a.currentInstructions(t.Context(), false); got != want || f.reads != 2 {
		t.Fatal("failed refresh discarded valid instructions")
	}
	f.check = nil
	if got := a.currentInstructions(t.Context(), false); got != f.view || f.reads != 3 {
		t.Error("failed refresh suppressed retry")
	}
}

// An operator can save a replacement while a previous SELECT still holds a snapshot.
type delayedInstructions struct {
	fixtureStore
	reading, saved chan struct{}
	latest         instructionView
}

func (d *delayedInstructions) loadInstructions(ctx context.Context) (instructionView, error) {
	select {
	case <-d.reading:
		return d.latest, nil
	default:
		close(d.reading)
	}
	select {
	case <-d.saved:
		return defaultInstructions(), nil
	case <-ctx.Done():
		return instructionView{}, ctx.Err()
	}
}

func (d *delayedInstructions) storeInstructions(_ context.Context, u instructionUpdate, by string) error {
	d.latest = defaultInstructions()
	d.latest.House, d.latest.HouseDefault, d.latest.UpdatedBy = *u.House, false, by
	close(d.saved)
	return nil
}

func TestSavingDuringAnInstructionReadReplacesTheCachedSnapshot(t *testing.T) {
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	d := &delayedInstructions{reading: make(chan struct{}), saved: make(chan struct{})}
	a := setup(t, d, "/unused")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); a.currentInstructions(ctx, false) }()
	select {
	case <-d.reading:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "PUT", "/instructions", strings.NewReader(`{"house_rules":"Use the new rules."}`)))
	<-done
	if w.Code != 200 || ctx.Err() != nil || a.currentInstructions(ctx, false) != d.latest || d.latest.House != "Use the new rules." {
		t.Fatal("stale instructions after save")
	}
}
