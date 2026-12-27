package inference

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestFirstTokenQueueIsolatedAcrossInterleavedStreams(t *testing.T) {
	original, alternate := NewFirstTokenWriter(nil), NewFirstTokenWriter(nil)
	stream := func(w *FirstTokenWriter, id int64) *streamResponse {
		return &streamResponse{dst: httptest.NewRecorder(), usage: &tracking{path: "v1/chat/completions"}, firstTokens: w, logID: id}
	}
	a, b, c := stream(original, 1), stream(alternate, 2), stream(original, 3)
	consume := func(s *streamResponse, second int64, chunk string) {
		t.Helper()
		s.usage.chunkAt = time.Unix(second, 0)
		if err := s.consume([]byte(chunk), 200, "text/event-stream"); err != nil {
			t.Fatal(err)
		}
	}

	// The first stream starts before the others and finishes last.
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"
	const done = "data: [DONE]\n\n"
	consume(a, 1, "")
	consume(a, 2, delta[:2])
	consume(b, 3, delta+done)
	consume(c, 4, delta+done)
	consume(a, 5, delta[2:])
	consume(a, 6, done)

	check := func(w *FirstTokenWriter, want ...firstToken) {
		t.Helper()
		if len(w.queue) != len(want) {
			t.Fatalf("got %d updates, want %d", len(w.queue), len(want))
		}
		for _, row := range want {
			if got := <-w.queue; got.id != row.id || !got.at.Equal(row.at) {
				t.Fatalf("update=%v, want %v", got, row)
			}
		}
	}
	check(original, firstToken{1, time.Unix(2, 0)}, firstToken{3, time.Unix(4, 0)})
	check(alternate, firstToken{2, time.Unix(3, 0)})
	if a.usage.firstToken == nil || !a.usage.firstToken.Equal(time.Unix(2, 0)) ||
		a.usage.first == nil || !a.usage.first.Equal(time.Unix(5, 0)) {
		t.Fatal("incorrect timestamp for the first fragment or generated content")
	}
	for _, s := range []*streamResponse{a, b, c} {
		if got := s.dst.(*httptest.ResponseRecorder).Body.String(); got != delta+done {
			t.Errorf("wrong stream body for log entry %d", s.logID)
		}
	}
}
