package inferencejobs

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"logos.local/orchestrator/identity"
)

func TestUploadJobRemainsWithOwnerUntilSettled(t *testing.T) {
	for _, tc := range []struct {
		operation string
		stream    bool
	}{
		{"transcriptions", true},
		{"translations", false},
	} {
		t.Run(tc.operation, func(t *testing.T) { checkUploadOwnership(t, tc.operation, tc.stream) })
	}
}

func checkUploadOwnership(t *testing.T, operation string, stream bool) {
	db := jobsDB(t)
	keys := newKeys()
	content := []byte("private-wave-content\x00\xff")
	calls := 0
	execute := func(w http.ResponseWriter, r *http.Request, k identity.Caller) {
		calls++
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || !bytes.Equal(data, content) || header.Filename != "voice.wav" || r.FormValue("model") != "local" || k.ID != 1 || r.Header.Get("Authorization") != "" {
			t.Fatal("incorrect resumed media job", err)
		}
		values, present := r.MultipartForm.Value["stream"]
		if present != stream || present && (len(values) != 1 || values[0] != "false") {
			t.Fatalf("unexpected stream field in %s: %v", operation, values)
		}
		publicJSON(w, 200, map[string]string{"text": "transcript"})
	}
	api := New(db, &identity.Public{Store: keys}, keys, localTarget, execute, nil, nil)
	peer := New(db, api.auth, keys, localTarget, execute, nil, nil)
	routes := http.NewServeMux()
	api.Routes(routes)
	submit := func() int64 {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		if err := form.WriteField("model", "alias"); err != nil {
			t.Fatal(err)
		}
		if stream {
			if err := form.WriteField("stream", "yes"); err != nil {
				t.Fatal(err)
			}
		}
		f, err := form.CreateFormFile("file", "voice.wav")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(content); err != nil {
			t.Fatal(err)
		}
		if err = form.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/jobs/openai/audio/"+operation, &body)
		r.Header.Set("Authorization", "Bearer fixture-private")
		r.Header.Set("Content-Type", form.FormDataContentType())
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, r)
		var res struct {
			ID int64 `json:"job_id"`
		}
		if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.ID == 0 {
			t.Fatal(w.Code, w.Body.String())
		}
		return res.ID
	}
	id := submit()
	var payload string
	if err := db.QueryRow("SELECT request_payload::text FROM jobs WHERE id=$1", id).Scan(&payload); err != nil || !strings.Contains(payload, "voice.wav") || strings.Contains(payload, "content_base64") || strings.Contains(payload, "private-wave-content") || strings.Contains(payload, base64.StdEncoding.EncodeToString(content)) || strings.Contains(payload, "fixture-private") {
		t.Fatal("incorrect durable upload metadata", err)
	}
	if _, err := peer.claim(t.Context()); err != sql.ErrNoRows {
		t.Fatal("foreign replica claimed an upload", err)
	}
	j, err := api.claim(t.Context())
	if err != nil || j.id != id {
		t.Fatal(j, err)
	}
	api.process(t.Context(), j)
	if r := request(routes, "GET", fmt.Sprintf("/jobs/%d", id), "fixture-private", ""); r.Code != 200 || !strings.Contains(r.Body.String(), "transcript") {
		t.Fatal(r.Code, r.Body.String())
	}
	if _, err := api.claim(t.Context()); err != sql.ErrNoRows || calls != 1 || len(api.uploads.items) != 0 {
		t.Fatal("repeated processing or retained upload", err, calls)
	}
	id = submit()
	if _, err = db.Exec("UPDATE jobs SET api_key_id=NULL WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	j, err = api.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	api.process(t.Context(), j)
	if calls != 1 || len(api.uploads.items) != 0 {
		t.Fatal("revoked owner consumed or retained audio")
	}
	id = submit()
	if _, err = db.Exec("DELETE FROM jobs WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if err = api.maintain(t.Context(), nil); err != nil || len(api.uploads.items) != 0 {
		t.Fatal("deleted upload retained", err)
	}
}
