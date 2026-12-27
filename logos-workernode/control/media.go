package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const mediaPolicyMessage = "Worker media must use base64 data: URLs or HTTP(S) URLs on explicitly allowed media domains; local files and other URL schemes are not allowed."

func mediaField(k string) bool {
	switch k {
	case "image", "image_url", "input_image", "audio", "audio_url", "input_audio", "video", "video_url", "input_video", "file", "file_url", "input_file", "document":
		return true
	}
	return false
}

func encodedMedia(s string) bool {
	if strings.ContainsAny(s, "\r\n") {
		return false
	}
	_, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(s)))
	return err == nil
}

func validMediaURL(value any, domains []string) bool {
	s, ok := value.(string)
	if !ok || strings.ContainsRune(s, '\\') || strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r < 32 || r == 127 }) >= 0 {
		return false
	}
	if strings.HasPrefix(s, "data:") {
		header, data, found := strings.Cut(s, ",")
		return found && strings.HasSuffix(header, ";base64") && encodedMedia(data)
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || !slices.Contains(domains, strings.ToLower(u.Hostname())) {
		return false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		return err == nil && n > 0 && n <= 65535
	}
	return true
}

func validateMedia(value any, domains []string, media, reference bool) bool {
	switch v := value.(type) {
	case map[string]any:
		media = media || mediaField(stringField(v, "type"))
		for k, child := range v {
			field := mediaField(k)
			if (k == "url" || strings.HasSuffix(k, "_url")) && (media || field) {
				if !validateMedia(child, domains, true, true) {
					return false
				}
			} else if s, ok := child.(string); ok && media && (k == "data" || k == "file_data") {
				if strings.HasPrefix(s, "data:") {
					if !validMediaURL(s, domains) {
						return false
					}
				} else if !encodedMedia(s) {
					return false
				}
			} else if !validateMedia(child, domains, media || field, field) {
				return false
			}
		}
	case []any:
		for _, part := range v {
			if !validateMedia(part, domains, media, reference) {
				return false
			}
		}
	default:
		if reference {
			return validMediaURL(v, domains)
		}
	}
	return true
}

func laneBody(payload map[string]any) (io.Reader, string, error) {
	form, ok := payload["_logos_multipart"].(map[string]any)
	if !ok {
		b, err := json.Marshal(payload)
		return bytes.NewReader(b), "application/json", err
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fields, _ := form["fields"].([]any)
	for _, item := range fields {
		pair, ok := item.([]any)
		if !ok || len(pair) != 2 {
			return nil, "", errors.New("invalid multipart field")
		}
		if err := w.WriteField(fmt.Sprint(pair[0]), fmt.Sprint(pair[1])); err != nil {
			return nil, "", err
		}
	}
	files, _ := form["files"].([]any)
	for _, item := range files {
		f, ok := item.(map[string]any)
		if !ok {
			return nil, "", errors.New("invalid encoded multipart file")
		}
		encoded, ok := f["content_base64"].(string)
		if !ok || strings.ContainsAny(encoded, "\r\n") {
			return nil, "", errors.New("invalid encoded multipart file")
		}
		contentType := stringField(f, "content_type")
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		if strings.ContainsAny(contentType, "\r\n") {
			return nil, "", errors.New("invalid multipart content type")
		}
		filename := stringField(f, "filename")
		if filename == "" {
			filename = "audio"
		}
		name := stringField(f, "field_name")
		if name == "" {
			name = "file"
		}
		disp := mime.FormatMediaType("form-data", map[string]string{"name": name, "filename": filename})
		if disp == "" {
			return nil, "", errors.New("invalid multipart filename or field")
		}
		part, err := w.CreatePart(textproto.MIMEHeader{"Content-Type": {contentType}, "Content-Disposition": {disp}})
		if err != nil {
			return nil, "", err
		}
		if _, err = io.Copy(part, base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded))); err != nil {
			return nil, "", errors.New("invalid encoded multipart file")
		}
	}
	err := w.Close()
	return &buf, w.FormDataContentType(), err
}
