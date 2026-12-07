package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestAliasHistoryRequiresValidParameters(t *testing.T) {
	g := Gateway{}
	for _, query := range []string{"", "alias=test&before_id=-1", "alias=test&before_id=invalid"} {
		r := httptest.NewRequest(http.MethodGet, "/v1/model-aliases/history?"+query, nil)
		w := httptest.NewRecorder()
		if !g.serveCatalog(w, r, gatewayKey{}) || w.Code != http.StatusBadRequest {
			t.Fatalf("query %q returned %d", query, w.Code)
		}
	}
}

func TestAliasHistoryFollowsGrantsAndAliasLifetime(t *testing.T) {
	db := aliasTestDB(t)
	g := Gateway{db: db}
	alias := queueID("review-default")
	var id int
	if err := db.QueryRow("INSERT INTO model_aliases(alias, model_id) VALUES ($1,501) RETURNING id", alias).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM model_aliases WHERE id=$1", id)
		_, _ = db.Exec("DELETE FROM audit_log WHERE target_type='model_alias' AND target_id=$1", strconv.Itoa(id))
	})
	get := func(key int, name, cursor string, status int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/v1/model-aliases/history?alias="+url.QueryEscape(name)+cursor, nil)
		if !g.serveCatalog(w, r, gatewayKey{id: key}) || w.Code != status {
			t.Fatalf("alias %q: HTTP %d: %s", name, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	get(-1, alias, "", 404)
	get(501, "unknown-"+alias, "", 404)

	// A move from an inaccessible model must expose only its visible side.
	var move int64
	if err := db.QueryRow(`INSERT INTO audit_log(action, target_type, target_id, before_state, after_state)
        VALUES ('model.alias_moved','model_alias',$1,'{"model_id":-1,"model_name":"hidden-model"}',
                '{"model_id":501,"model_name":"bench-cloud-model"}') RETURNING id`, strconv.Itoa(id)).Scan(&move); err != nil {
		t.Fatal(err)
	}
	type change struct {
		Action        string
		PreviousModel *string `json:"previous_model"`
		Model         string
	}
	type page struct {
		Current string `json:"current_model"`
		Changes []change
	}
	read := func(cursor string) page {
		t.Helper()
		var p page
		if err := json.Unmarshal(get(501, strings.ToUpper(alias), cursor, 200), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := read("")
	if p.Current != "bench-cloud-model" || len(p.Changes) != 2 || p.Changes[0].Action != "model.alias_moved" ||
		p.Changes[0].PreviousModel != nil || p.Changes[0].Model != p.Current || p.Changes[1].Action != "model.alias_assigned" {
		t.Fatalf("unexpected history: %+v", p)
	}
	cursor := "&before_id=" + strconv.FormatInt(move, 10)
	if p := read(cursor); len(p.Changes) != 1 || p.Changes[0].Action != "model.alias_assigned" {
		t.Fatalf("unexpected second page: %+v", p)
	}
	// Legacy aliases already have move records but no assignment event.
	if _, err := db.Exec("DELETE FROM audit_log WHERE target_type='model_alias' AND target_id=$1 AND action='model.alias_assigned'", strconv.Itoa(id)); err != nil {
		t.Fatal(err)
	}
	if p := read(""); len(p.Changes) != 1 || p.Changes[0].Action != "model.alias_moved" {
		t.Fatalf("legacy move history: %+v", p)
	}
	// A configuration restore can recreate an alias with the same numeric ID.
	if _, err := db.Exec("DELETE FROM model_aliases WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	get(501, alias, "", 404)
	if _, err := db.Exec("INSERT INTO model_aliases(id,alias,model_id) VALUES($1,$2,501)", id, alias); err != nil {
		t.Fatal(err)
	}
	if p := read(cursor); len(p.Changes) != 0 {
		t.Fatalf("old history after restore: %+v", p)
	}
}
