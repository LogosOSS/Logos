package protocols

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

func AudioUpload(path string) bool {
	return path == "v1/audio/transcriptions" || path == "v1/audio/translations"
}

type BodyError struct {
	Code    int
	Message string
}

func (e *BodyError) Error() string { return e.Message }

type Upload struct {
	fields      [][2]string
	name, media string
	file        []byte
}

func positiveBytes(key string, fallback int64) int64 {
	n, err := strconv.ParseInt(os.Getenv(key), 10, 64)
	if err != nil || n < 1 || n > int64(^uint(0)>>1)-(5<<20) {
		return fallback
	}
	return n
}

// ReadUpload is called only after authentication. Keep the one file in memory,
// enforce limits on chunked requests, and preserve repeated form fields.
func ReadUpload(w http.ResponseWriter, r *http.Request) (*Upload, *BodyError) {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "multipart/form-data" {
		return nil, &BodyError{415, "Audio transcription requests require multipart/form-data"}
	}
	if err != nil || params["boundary"] == "" {
		return nil, &BodyError{400, "Invalid multipart form data"}
	}
	fileLimit := positiveBytes("LOGOS_MAX_AUDIO_UPLOAD_BYTES", 25<<20)
	limit := positiveBytes("LOGOS_MAX_AUDIO_REQUEST_BYTES", fileLimit+(5<<20))
	fieldLimit := positiveBytes("LOGOS_MAX_AUDIO_FORM_FIELD_BYTES", 64<<10)
	if r.ContentLength > limit {
		return nil, &BodyError{413, fmt.Sprintf("Audio request exceeds the %d-byte request limit", limit)}
	}
	readFailure := func(err error) *BodyError {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return &BodyError{413, fmt.Sprintf("Audio request exceeds the %d-byte request limit", limit)}
		}
		return &BodyError{400, "Invalid multipart form data"}
	}
	limited := http.MaxBytesReader(w, r.Body, limit)
	defer limited.Close()
	reader := multipart.NewReader(limited, params["boundary"])
	u := new(Upload)
	seenModel := false
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, readFailure(err)
		}
		name := part.FormName()
		if name == "" || name == "_logos_multipart" || strings.ContainsAny(name, "\r\n\x00") {
			return nil, &BodyError{400, "Invalid multipart form field"}
		}
		_, disposition, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if err != nil {
			return nil, &BodyError{400, "Invalid multipart form data"}
		}
		if filename, file := disposition["filename"]; file {
			if u.name != "" || name != "file" {
				return nil, &BodyError{400, "Audio transcription requests require a single 'file' upload"}
			}
			b, err := io.ReadAll(io.LimitReader(part, fileLimit+1))
			if err != nil {
				return nil, readFailure(err)
			}
			if int64(len(b)) > fileLimit {
				return nil, &BodyError{413, fmt.Sprintf("Audio file exceeds the %d-byte upload limit", fileLimit)}
			}
			if filename == "" {
				filename = "audio"
			}
			u.file, u.name, u.media = b, filename, part.Header.Get("Content-Type")
			if u.media == "" {
				u.media = "application/octet-stream"
			}
		} else {
			if len(u.fields) >= 64 {
				return nil, &BodyError{400, "Too many multipart fields"}
			}
			b, err := io.ReadAll(io.LimitReader(part, fieldLimit+1))
			if err != nil {
				return nil, readFailure(err)
			}
			if int64(len(b)) > fieldLimit || !utf8.Valid(b) {
				return nil, &BodyError{400, "Invalid multipart text field"}
			}
			if name == "model" {
				if seenModel {
					return nil, &BodyError{400, "Expected a single multipart model"}
				}
				if strings.TrimSpace(string(b)) == "" {
					return nil, &BodyError{400, "Audio transcription requests require a nonempty model"}
				}
				seenModel = true
			}
			u.fields = append(u.fields, [2]string{name, string(b)})
		}
		if err := part.Close(); err != nil {
			return nil, readFailure(err)
		}
	}
	if !seenModel {
		return nil, &BodyError{400, "Audio transcription requests require a 'model' form field"}
	}
	if u.name == "" {
		return nil, &BodyError{400, "Audio transcription requests require a 'file' upload"}
	}
	return u, nil
}
func (u *Upload) Set(name, value string) {
	kept := u.fields[:0]
	for _, field := range u.fields {
		if field[0] != name {
			kept = append(kept, field)
		}
	}
	u.fields = append(kept, [2]string{name, value})
}
func (u *Upload) Stream() bool {
	for i := len(u.fields) - 1; i >= 0; i-- {
		if u.fields[i][0] == "stream" {
			switch strings.ToLower(strings.TrimSpace(u.fields[i][1])) {
			case "true", "1", "on", "yes":
				return true
			}
			return false
		}
	}
	return false
}
func (u *Upload) fileInfo() map[string]any {
	return map[string]any{"field_name": "file", "filename": u.name, "content_type": u.media, "size": len(u.file)}
}
func (u *Upload) Fields() map[string]any {
	result := map[string]any{}
	for _, p := range u.fields {
		result[p[0]] = p[1]
	}
	return result
}
func (u *Upload) Audit() map[string]any {
	result := u.Fields()
	result["files"] = []any{u.fileInfo()}
	return result
}
func (u *Upload) WorkerPayload() map[string]any {
	fields := u.Fields()
	file := u.fileInfo()
	file["content_base64"] = u.file
	fields["_logos_multipart"] = map[string]any{"fields": u.fields, "files": []any{file}}
	return fields
}
func (u *Upload) HTTP(r *http.Request) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, f := range u.fields {
		if err := writer.WriteField(f[0], f[1]); err != nil {
			return err
		}
	}
	disposition := mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": u.name})
	if disposition == "" || strings.ContainsAny(u.media, "\r\n") {
		return fmt.Errorf("invalid file metadata")
	}
	part, err := writer.CreatePart(textproto.MIMEHeader{"Content-Disposition": {disposition}, "Content-Type": {u.media}})
	if err != nil {
		return err
	}
	if _, err = part.Write(u.file); err != nil {
		return err
	}
	if err = writer.Close(); err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
	r.ContentLength = int64(body.Len())
	r.GetBody = nil
	r.Header.Set("Content-Type", writer.FormDataContentType())
	return nil
}
func (u *Upload) AuditJSON() json.RawMessage { raw, _ := json.Marshal(u.Audit()); return raw }
