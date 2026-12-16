package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed prompts/house_rules.txt
var shippedHouseRules string

//go:embed prompts/environment_notes.txt
var shippedEnvironmentNotes string

type instructionView struct {
	House        string `json:"house_rules"`
	Notes        string `json:"environment_notes"`
	HouseDefault bool   `json:"house_rules_default"`
	NotesDefault bool   `json:"environment_notes_default"`
	UpdatedBy    string `json:"updated_by"`
}

func defaultInstructions() instructionView {
	return instructionView{House: strings.TrimSpace(shippedHouseRules), Notes: strings.TrimSpace(shippedEnvironmentNotes), HouseDefault: true, NotesDefault: true}
}

type instructionUpdate struct {
	House, Notes           *string
	WriteHouse, WriteNotes bool
}

func (d database) loadInstructions(ctx context.Context) (instructionView, error) {
	result := defaultInstructions()
	var house, notes, by *string
	err := d.QueryRowContext(ctx, "SELECT house_rules,environment_notes,updated_by FROM agent_instructions WHERE id=1").Scan(&house, &notes, &by)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if house != nil {
		result.House = *house
		result.HouseDefault = false
	}
	if notes != nil {
		result.Notes = *notes
		result.NotesDefault = false
	}
	if by != nil {
		result.UpdatedBy = *by
	}
	return result, nil
}
func (d database) storeInstructions(ctx context.Context, u instructionUpdate, by string) error {
	_, err := d.ExecContext(ctx, `INSERT INTO agent_instructions(id,house_rules,environment_notes,updated_by,updated_at) VALUES(1,$1,$2,$3,now())
		ON CONFLICT(id) DO UPDATE SET house_rules=CASE WHEN $4 THEN EXCLUDED.house_rules ELSE agent_instructions.house_rules END,
		environment_notes=CASE WHEN $5 THEN EXCLUDED.environment_notes ELSE agent_instructions.environment_notes END,updated_by=EXCLUDED.updated_by,updated_at=EXCLUDED.updated_at`,
		u.House, u.Notes, by, u.WriteHouse, u.WriteNotes)
	return err
}

type instructionCache struct {
	mu      sync.Mutex
	state   instructionView
	expires time.Time
}

func (a *agentAPI) instructions(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "PUT" {
		w.Header().Set("Allow", "GET, PUT")
		reject(w, 405, "Method Not Allowed")
		return
	}
	p, ok := a.requireOperator(w, r)
	if !ok {
		return
	}
	var update instructionUpdate
	if r.Method == "PUT" {
		dec := json.NewDecoder(r.Body)
		var data map[string]any
		if err := dec.Decode(&data); err != nil || data == nil || dec.Decode(new(any)) != io.EOF {
			reject(w, 422, "Invalid instructions")
			return
		}
		for _, half := range []struct {
			name  string
			text  **string
			write *bool
		}{{"house_rules", &update.House, &update.WriteHouse}, {"environment_notes", &update.Notes, &update.WriteNotes}} {
			value, sent := data[half.name]
			if sent && value != nil {
				text, ok := value.(string)
				if !ok || utf8.RuneCountInString(text) > 20000 {
					reject(w, 422, "Invalid instructions")
					return
				}
				*half.text = &text
			}
			*half.write = sent
			if raw, found := data["reset_"+half.name]; found {
				reset, ok := boolArg(raw)
				if !ok {
					reject(w, 422, "Invalid instructions")
					return
				}
				if reset {
					*half.write = true
					*half.text = nil
				}
			}
		}
	}
	if r.Method == "PUT" {
		if err := a.store.storeInstructions(r.Context(), update, p.name); err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
	}
	respond(w, 200, a.currentInstructions(r.Context(), r.Method == "PUT"))
}

func (a *agentAPI) currentInstructions(ctx context.Context, refresh bool) instructionView {
	cache := &a.instructionCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if refresh || !time.Now().Before(cache.expires) {
		if fresh, err := a.store.loadInstructions(ctx); err == nil {
			cache.state = fresh
			cache.expires = time.Now().Add(5 * time.Second)
		} else if refresh {
			cache.expires = time.Time{}
		}
	}
	return cache.state
}
