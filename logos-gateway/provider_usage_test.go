package main

import "testing"

func TestCacheWriteDurationsOverrideAggregate(t *testing.T) {
	for _, tc := range []struct {
		payload          string
		ordinary, hourly int64
	}{
		{`{"cache_creation_input_tokens":150,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":150}}`, 0, 150},
		{`{"cacheWriteInputTokens":150,"cacheDetails":[{"cacheTtl":"PT5M","inputTokens":90},{"cacheTtl":"1h","inputTokens":50},{"ttl":"other","inputTokens":10}]}`, 100, 50},
	} {
		got := normalize(objectOf([]byte(tc.payload)))
		if got["prompt_cache_write_tokens"] != tc.ordinary || got["prompt_cache_write_1h_tokens"] != tc.hourly || got["usage_shape_disjoint"] != 1 {
			t.Fatalf("got %v for %s", got, tc.payload)
		}
	}
}
