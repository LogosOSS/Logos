package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"logos.local/agent/prompts"
)

func TestFleetTaskSharesFactsAndRetainsScopedNotes(t *testing.T) {
	hosts := []secMap{{"key": "fixture-b", "kind": "vm"}, {"key": "fixture-a", "kind": "vm"}}
	facts := []secMap{
		{"kind": "host", "key": "fixture-b", "hosts": hosts[:1], "findings": []any{}},
		{"kind": "host", "key": "fixture-a", "hosts": hosts[1:], "findings": []any{}},
	}
	notes := []secMap{
		{"id": int64(3), "fact": "Shared note", "scope": secMap{}, "hosts": []string{"fixture-a", "fixture-b"}},
		{"id": int64(1), "fact": "Local note", "scope": secMap{"host": "fixture-a"}, "hosts": []string{"fixture-a"}},
	}
	claims := []secClaim{
		{id: 11, e: secMap{"subjects": facts, "notes": notes}},
		{id: 12, e: secMap{"subjects": facts, "notes": notes[:1]}},
	}
	task := secBatchTask(nil, claims)
	template, raw, ok := strings.Cut(task, "\nEvidence snapshot:\n")
	if !ok || template == "" || template != prompts.SecurityFleet {
		t.Fatal("missing fleet template")
	}
	var v struct {
		IDs         []int                      `json:"assessment_ids"`
		Groups      []struct{ Hosts []string } `json:"host_groups"`
		Notes       []struct{ ID int }
		Assessments []struct {
			Notes []struct {
				ID    int
				Hosts []string
			}
		}
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Groups) != 1 || !slices.Equal(v.Groups[0].Hosts, []string{"fixture-a", "fixture-b"}) || !slices.Equal(v.IDs, []int{11, 12}) {
		t.Fatal("identical host facts must occur once, without reordering the assessments")
	}
	if len(v.Notes) != 2 || v.Notes[0].ID != 1 || v.Notes[1].ID != 3 || len(v.Assessments) != 2 {
		t.Fatal("the shared note must appear only once in the sorted list")
	}
	first, second := v.Assessments[0].Notes, v.Assessments[1].Notes
	if len(first) != 2 || len(second) != 1 || first[0].ID != 3 || second[0].ID != 3 || first[0].Hosts != nil || second[0].Hosts != nil {
		t.Fatal("shared references must omit the complete host list")
	}
	if first[1].ID != 1 || !slices.Equal(first[1].Hosts, []string{"fixture-a"}) {
		t.Fatal("a scoped reference must retain its host list")
	}
}
