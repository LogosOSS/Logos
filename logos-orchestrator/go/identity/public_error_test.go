package identity

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
)

func TestPublicErrorEnvelope(t *testing.T) {
	for _, tc := range []struct {
		code int
		kind string
	}{
		{400, "invalid_request_error"}, {401, "authentication_error"}, {403, "permission_error"},
		{404, "not_found_error"}, {409, "conflict_error"}, {422, "invalid_request_error"},
		{429, "rate_limit_error"}, {504, "timeout_error"}, {500, "api_error"}, {502, "api_error"},
		{418, "invalid_request_error"}, {503, "api_error"},
	} {
		t.Run(strconv.Itoa(tc.code), func(t *testing.T) {
			r := httptest.NewRecorder()
			PublicError(r, tc.code, "bad request")
			var got map[string]any
			want := map[string]any{"error": map[string]any{"message": "bad request", "type": tc.kind}}
			if r.Code != tc.code || r.Header().Get("Content-Type") != "application/json" || json.Unmarshal(r.Body.Bytes(), &got) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %d %v %q, want %d %v", r.Code, r.Header(), r.Body, tc.code, want)
			}
		})
	}
}
