package worker

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

type modelWindowRows map[string]map[string]ContextWindow

func (rows modelWindowRows) readWindows(_ context.Context, query string) (map[string]ContextWindow, error) {
	return rows[query], nil
}

func TestModelWindowSources(t *testing.T) {
	registry := NewRegistry(time.Minute)
	addWorker := func(id int64, raw string) {
		t.Helper()
		var runtime map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &runtime); err != nil {
			t.Fatal(err)
		}
		registry.sessions[id] = &session{Snapshot: Snapshot{Runtime: runtime}}
	}
	addWorker(1, `{
		"lanes":[
			{"model":"served","context_length":4096,"backend_metrics":{"max_model_len":40960}},
			{"model":"configured","context_length":16384,"backend_metrics":{"max_model_len":0}},
			{"model":"shared","backend_metrics":{"max_model_len":40960}},
			{"model":"calibrated","context_length":4096},
			{"model":"explicit","context_length":20480},
			{"model":"unknown","context_length":4096},
			{"model":"range","backend_metrics":{"max_model_len":262144}},
			{"model":"mixed","backend_metrics":{"max_model_len":33000}},
			{"model":"measured","backend_metrics":{"max_model_len":33000}}
		],
		"model_profiles":{
			"calibrated":{"calibration_max_model_len":24576},
			"range":{"max_context_length":262144},
			"cold":{"max_context_length":131072},
			"raised":{"max_context_length":33000},
			"preserved":{"max_context_length":262144},
			"measured":{"max_context_length":33000}
		}
	}`)
	addWorker(2, `{"lanes":[
		{"model":"shared","backend_metrics":{"max_model_len":32768}},
		{"model":"range","backend_metrics":{"max_model_len":33000}}
	]}`)
	rows := modelWindowRows{
		cloudWindows: {
			"minimum_only": {Min: 8192},
			"upstream":     {Min: 262144, Max: 262144, Overall: 262144},
			"mixed":        {Min: 262144, Overall: 262144},
			"reported":     {Min: 65536, Max: 65536, Overall: 65536},
		},
		historicWindows: {
			"raised":    {Overall: 262144},
			"preserved": {Overall: 33000},
		},
		catalogWindows: {
			"catalog":  {Min: 1050000, Max: 1050000, Overall: 1050000},
			"measured": {Min: 131072, Max: 131072, Overall: 131072},
			"reported": {Min: 131072, Max: 131072, Overall: 131072},
		},
	}
	windows := ContextWindows{Registry: registry, Store: rows}
	got := windows.Stats(t.Context())
	want := map[string]ContextWindow{
		"served":       {Min: 40960, Max: 40960},
		"configured":   {Min: 16384, Max: 16384},
		"shared":       {Min: 32768, Max: 40960},
		"calibrated":   {Min: 24576, Max: 24576, Overall: 24576},
		"explicit":     {Min: 20480, Max: 20480},
		"range":        {Min: 33000, Max: 262144, Overall: 262144},
		"cold":         {Overall: 131072},
		"raised":       {Overall: 262144},
		"preserved":    {Overall: 262144},
		"minimum_only": {Min: 8192, Max: 8192, Overall: 8192},
		"upstream":     {Min: 262144, Max: 262144, Overall: 262144},
		"mixed":        {Min: 33000, Max: 262144, Overall: 262144},
		"catalog":      {Min: 1050000, Max: 1050000, Overall: 1050000},
		"measured":     {Min: 33000, Max: 33000, Overall: 33000},
		"reported":     {Min: 65536, Max: 65536, Overall: 65536},
	}
	for name, expected := range want {
		t.Run(name, func(t *testing.T) {
			if got[name] != expected {
				t.Fatalf("context window = %+v, want %+v", got[name], expected)
			}
		})
	}
	t.Run("unknown", func(t *testing.T) {
		if _, ok := got["unknown"]; ok {
			t.Fatal("the default lane size is not a reported window")
		}
	})
}

func TestModelWindowsWithoutWorkers(t *testing.T) {
	windows := ContextWindows{
		Registry: NewRegistry(time.Minute),
		Store:    modelWindowRows{historicWindows: {"offline": {Overall: 262144}}},
	}
	got := windows.Stats(t.Context())
	if len(got) != 1 || got["offline"] != (ContextWindow{Overall: 262144}) {
		t.Fatalf("historic ceiling without a live lane: %+v", got)
	}
}
