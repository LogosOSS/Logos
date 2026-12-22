package main

import (
	"slices"
	"testing"
)

func TestDraftAcceptancePerPositionAcrossEngines(t *testing.T) {
	raw := `vllm:spec_decode_num_drafts_total{engine="0"} 100
vllm:spec_decode_num_drafts_total{engine="1"} 100
vllm:spec_decode_num_accepted_tokens_per_pos_total{engine="0",position="0"} 90
vllm:spec_decode_num_accepted_tokens_per_pos_total{engine="1",position="0"} 60
vllm:spec_decode_num_accepted_tokens_per_pos_total{engine="1",position="2"} 10
vllm:spec_decode_num_accepted_tokens_per_pos_created{position="2"} 1796661400
vllm:spec_decode_num_accepted_tokens_per_pos_total{position="999999999"} 1
`
	metrics, _ := vllmMetrics(raw)
	if got, _ := metrics["mtp_acceptance_rate_per_position"].([]float64); !slices.Equal(got, []float64{0.75, 0, 0.05}) {
		t.Fatal(got)
	}
}
