package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

type instructionFixture struct {
	fixtureStore
	latest instructionUpdate
	view   instructionView
	reads  int
}

func (s *instructionFixture) loadInstructions(context.Context) (instructionView, error) {
	s.reads++
	return s.view, s.check
}
func (s *instructionFixture) storeInstructions(_ context.Context, u instructionUpdate, by string) error {
	s.latest = u
	s.view.UpdatedBy = by
	if u.WriteHouse {
		if u.House != nil {
			s.view.House = *u.House
			s.view.HouseDefault = false
		} else {
			s.view.House = defaultInstructions().House
			s.view.HouseDefault = true
		}
	}
	return s.check
}
func TestInstructionUpdatesArePerField(t *testing.T) {
	f := &instructionFixture{view: defaultInstructions()}
	api := setup(t, f, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	run := func(method, body string, want int) instructionView {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(method, "/instructions", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		var state instructionView
		if want == 200 && json.Unmarshal(w.Body.Bytes(), &state) != nil {
			t.Fatal(w.Body)
		}
		return state
	}
	initial := run("GET", "", 200)
	run("GET", "", 200)
	if f.reads != 1 || !initial.HouseDefault || !strings.Contains(initial.House, "Commits and pull requests") || !strings.Contains(initial.Notes, "Environment notes") {
		t.Fatal(initial)
	}
	blank := run("PUT", `{"house_rules":""}`, 200)
	if blank.HouseDefault || blank.House != "" || !f.latest.WriteHouse || f.latest.WriteNotes || blank.UpdatedBy != "dev" {
		t.Fatal(blank, f.latest)
	}
	reset := run("PUT", `{"reset_house_rules":true}`, 200)
	if !reset.HouseDefault || reset.House != initial.House || f.latest.WriteNotes {
		t.Fatal(reset)
	}
	run("PUT", `{"house_rules":5}`, 422)
	run("PUT", `{"reset_house_rules":"unknown"}`, 422)
}
func testInstructionsSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec("ALTER TABLE agent_instructions ADD PRIMARY KEY(id)"); err != nil {
		t.Fatal(err)
	}
	before, err := d.loadInstructions(ctx)
	if err != nil || !before.HouseDefault {
		t.Fatal(before, err)
	}
	house, notes := "rules", "notes"
	if err := d.storeInstructions(ctx, instructionUpdate{&house, &notes, true, true}, "first"); err != nil {
		t.Fatal(err)
	}
	if err := d.storeInstructions(ctx, instructionUpdate{WriteHouse: true}, "second"); err != nil {
		t.Fatal(err)
	}
	state, err := d.loadInstructions(ctx)
	if err != nil || !state.HouseDefault || state.NotesDefault || state.Notes != "notes" || state.UpdatedBy != "second" {
		t.Fatal(state, err)
	}
}
