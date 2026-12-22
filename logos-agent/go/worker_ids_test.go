package main

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestEgressGrantSessionIDForms(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	for _, tc := range []struct {
		value string
		code  int
	}{
		{"7", 200}, {"7.0", 200}, {`"7"`, 200}, {`"007"`, 200},
		{`"7.0"`, 422}, {`"7e0"`, 422}, {`"7.000000000000000001"`, 422},
		{`"invalid"`, 422}, {"null", 422}, {"7.5", 422}, {"8", 404},
		{`"  +007 "`, 200}, {`"0_7"`, 200}, {`"7_"`, 422}, {`"7__0"`, 422},
		{`"9223372036854775808"`, 422}, {`"7.00"`, 422}, {`"007.0"`, 422},
		{"7e0", 200}, {"9223372036854775808", 422}, {"-9223372036854775809", 422}, {"true", 422}, {"[]", 422}, {"{}", 422},
	} {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, request("/worker/v1/store/egress_grant", `{"session_id":`+tc.value+`}`))
		if rec.Code != tc.code {
			t.Errorf("session_id %s returned %d, want %d", tc.value, rec.Code, tc.code)
		}
	}
}

type volumeRecorder struct {
	fixtureStore
	removed []int64
}

func (s *volumeRecorder) removeVolume(_ context.Context, id int64) error {
	s.removed = append(s.removed, id)
	return nil
}

func TestVolumeAcknowledgmentUsesExactPathID(t *testing.T) {
	store := &volumeRecorder{}
	api := setup(t, store, "/unused")
	for _, tc := range []struct {
		key    string
		want   int64
		status int
	}{
		{"007", 7, 200}, {"+7", 7, 200}, {"%207%20", 7, 200}, {"7.0", 7, 200}, {"0_7.00", 7, 200},
		{"9007199254740993.0", 9007199254740993, 200},
		{"7e0", 0, 422}, {"7.000000000000000001", 0, 422}, {"7_0.0_0", 0, 422}, {"7.", 0, 422},
		{"7.3", 0, 422}, {"7__0", 0, 422}, {"7%20.0", 0, 422}, {"9223372036854775808", 0, 422},
		{"-9223372036854775809", 0, 422},
	} {
		store.removed = nil
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, request("/worker/v1/volumes/"+tc.key+"/removed", "{}"))
		var want []int64
		if tc.status == 200 {
			want = []int64{tc.want}
		}
		if rec.Code != tc.status || !slices.Equal(store.removed, want) {
			t.Errorf("key %q returned %d and acknowledged %v, want %d with ID %d", tc.key, rec.Code, store.removed, tc.status, tc.want)
		}
	}
}
