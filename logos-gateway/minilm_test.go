package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/lib/pq"
	"logos.local/gateway/answerreuse"
	"logos.local/gateway/minilm"
)

// Python reference: SentenceTransformer at the pinned image revision, CPU FP32,
// encode("query: " + text, normalize_embeddings=True). Vector is little-endian.
type goldenEmbedding struct {
	Text, NFD, Vector string
	IDs               []int
}

func referenceQuestions(t *testing.T) []goldenEmbedding {
	t.Helper()
	buf, err := os.ReadFile("testdata/minilm.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenEmbedding
	if err := json.Unmarshal(buf, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}
func referenceVector(t *testing.T, encoded string) []float32 {
	t.Helper()
	buf, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(buf) != 4*minilm.Width {
		t.Fatal("invalid reference embedding", err)
	}
	v := make([]float32, minilm.Width)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
	}
	return v
}
func TestMiniLMReferenceEmbeddings(t *testing.T) {
	dir := os.Getenv("LOGOS_ANSWER_ENCODER_DIR")
	if dir == "" {
		t.Skip("set LOGOS_ANSWER_ENCODER_DIR to the pinned model directory")
	}
	model, err := minilm.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range referenceQuestions(t) {
		text := "query: " + tc.NFD
		if ids := model.Tokenize(text); !slices.Equal(ids, tc.IDs) {
			t.Errorf("%q tokens %v, want %v", tc.Text, ids, tc.IDs)
		}
		v, err := model.Encode(t.Context(), text)
		if err != nil {
			t.Fatal(err)
		}
		want := referenceVector(t, tc.Vector)
		var worst float64
		for i, value := range want {
			worst = max(worst, math.Abs(float64(v[i]-value)))
		}
		if worst > 1e-5 || minilm.Dot(want, v) < 0.99999 {
			t.Errorf("%q maximum coordinate error %g, cosine %g", tc.Text, worst, minilm.Dot(want, v))
		}
	}
}
func TestMiniLMSemanticAnswerReuse(t *testing.T) {
	if os.Getenv("LOGOS_ANSWER_ENCODER_DIR") == "" {
		t.Skip("requires the reference encoder")
	}
	g := Gateway{db: queueTestDatabase(t)}
	cases := referenceQuestions(t)
	scope := "team:501:" + queueID("semantic-test")
	t.Cleanup(func() { _, _ = g.db.Exec("DELETE FROM answer_cache WHERE context_id=$1", scope) })
	// Leave the paraphrase out of the seeded set, as it would be on its first request.
	for _, i := range []int{0, 2, 3} {
		c := cases[i]
		if _, err := g.db.Exec(`INSERT INTO answer_cache(context_id,question_raw,question_normalized,embedding,intent,answer_template,source)
			VALUES($1,$2,$2,$3,'delivery','Track your package','seed')`, scope, c.Text, pq.Array(referenceVector(t, c.Vector))); err != nil {
			t.Fatal(err)
		}
	}
	hit, err := answerreuse.Lookup(t.Context(), g.db, g.encoder.encode, scope, cases[1].Text)
	if err != nil || !hit.Agreed || hit.Score < 0.85 || hit.Text != "Track your package" {
		t.Fatalf("paraphrase: %+v, %v", hit, err)
	}
	miss, err := answerreuse.Lookup(t.Context(), g.db, g.encoder.encode, scope, cases[5].Text)
	if err != nil || miss.Score >= 0.85 {
		t.Fatalf("unrelated question: %+v, %v", miss, err)
	}
}
