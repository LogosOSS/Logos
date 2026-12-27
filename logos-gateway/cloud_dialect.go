package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Read only form metadata for model authorization. Audio and image parts stay
// in their original MIME envelope, including filenames, repeated fields and order.
func inferenceFields(op, ct string, body []byte) (object, error) {
	if !strings.HasPrefix(strings.ToLower(ct), "multipart/") {
		return parseObject(body), nil
	}
	media, params, err := mime.ParseMediaType(ct)
	if err != nil || media != "multipart/form-data" || params["boundary"] == "" {
		return nil, errors.New("Invalid multipart/form-data boundary")
	}
	fields := object{}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			return fields, nil
		}
		if err != nil {
			return nil, errors.New("Invalid multipart/form-data body")
		}
		name := part.FormName()
		if !formInferenceField(op, name) {
			continue
		}
		if part.FileName() != "" || len(fields[name]) != 0 {
			return nil, errors.New("Expected a single multipart text field: " + name)
		}
		maxField := int64(8192)
		if name == "prompt" || name == "input" {
			maxField = int64(len(body))
		}
		value, err := io.ReadAll(io.LimitReader(part, maxField+1))
		if err != nil || int64(len(value)) > maxField {
			return nil, errors.New("Invalid multipart text field")
		}
		fields[name], _ = json.Marshal(string(value))
	}
}

func formInferenceField(op, name string) bool {
	switch name {
	case "model", "stream":
		return true
	case "response_format":
		return op == "audio/transcriptions" || op == "audio/translations"
	case "prompt", "input":
		return true
	case "size":
		return isImageOperation(op) || op == "audio/speech"
	case "n":
		return isImageOperation(op)
	case "seconds", "duration", "resolution":
		return op == "audio/speech"
	default:
		return false
	}
}

const (
	fromChat       = "messages-from-chat"
	fromResponses  = "messages-from-responses"
	fromMessages   = "chat-from-messages"
	nativeMessages = "native-messages"
	countMessages  = "count-messages"
)

type document = map[string]any

func obj(v any) document { m, _ := v.(map[string]any); return m }
func arr(v any) []any    { a, _ := v.([]any); return a }
func str(v any) string   { s, _ := v.(string); return s }
func firstText(values ...any) string {
	for _, v := range values {
		if s := str(v); s != "" {
			return s
		}
	}
	return ""
}
func number(v any) int64 {
	switch n := v.(type) {
	case json.Number:
		a, _ := n.Int64()
		return a
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}
func decodeDoc(raw []byte) document {
	var m document
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&m) != nil {
		return nil
	}
	return m
}
func compactValue(v any) string { b, _ := json.Marshal(v); return string(b) }
func copyParams(dst, src document, keys ...string) {
	for _, k := range keys {
		if v := src[k]; v != nil {
			dst[k] = v
		}
	}
}
func renameParam(dst, src document, out, in string) {
	if v := src[in]; v != nil {
		dst[out] = v
	}
}
func parts(v any) []any {
	if s, ok := v.(string); ok {
		return []any{document{"type": "text", "text": s}}
	}
	return arr(v)
}
func plain(v any, separator string) string {
	if s, ok := v.(string); ok {
		return s
	}
	var text []string
	for _, el := range arr(v) {
		b := obj(el)
		if s := str(b["text"]); s != "" {
			text = append(text, s)
		}
	}
	return strings.Join(text, separator)
}

var billingMarker = regexp.MustCompile(`(?i)^x-anthropic-billing-header:[ \t]*(?:[\w.\-]+=[^;\n]*;[ \t]*)+`)

func stripBilling(m document) {
	switch sys := m["system"].(type) {
	case string:
		if billingMarker.MatchString(sys) {
			if s := strings.TrimLeft(billingMarker.ReplaceAllString(sys, ""), "\r\n"); s != "" {
				m["system"] = s
			} else {
				delete(m, "system")
			}
		}
	case []any:
		if len(sys) == 0 {
			return
		}
		b := obj(sys[0])
		s := str(b["text"])
		if !billingMarker.MatchString(s) {
			return
		}
		if s = strings.TrimLeft(billingMarker.ReplaceAllString(s, ""), "\r\n"); s != "" {
			b["text"] = s
		} else if len(sys) > 1 {
			m["system"] = sys[1:]
		} else {
			delete(m, "system")
		}
	}
}

var azureNativeMessages = regexp.MustCompile(`^/openai/deployments/([^/]+)/anthropic/v1/messages/?$`)

func cloudRequest(r *http.Request, op string, fields object, body []byte, d *deployment) ([]byte, error) {
	messages := op == "messages" || op == "messages/count_tokens"
	native := strings.EqualFold(d.cloudKind, "anthropic")
	endpoint, _ := url.Parse(d.endpoint)
	pinned := strings.TrimRight(endpointPath(endpoint), "/")
	claudeEndpoint := strings.HasSuffix(pinned, "/messages")
	if meteredOperation(op, r, *d) {
		d.meter = newOperationMeter(op, fields)
	}
	if !messages && !(op == "chat/completions" && (native || claudeEndpoint)) {
		d.transcriptFormat = whisperFormat(op, fields, d.name)
		if isImageOperation(op) {
			d.images = &imageBilling{direct: true, modelName: d.name, size: textOf(fields["size"])}
		}
		if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/") {
			updates := make(map[string]string)
			if model := firstText(d.azureModel, d.requestModel); model != "" {
				updates["model"] = model
			}
			if d.transcriptFormat != "" {
				updates["response_format"] = "verbose_json"
			}
			return rewriteMultipartFields(r.Header.Get("Content-Type"), body, updates)
		}
		if d.transcriptFormat != "" {
			fields["response_format"] = json.RawMessage(`"verbose_json"`)
			body, _ = json.Marshal(fields)
		}
		if d.requestModel != "" && d.azureModel == "" {
			fields["model"], _ = json.Marshal(d.requestModel)
			body, _ = json.Marshal(fields)
		}
		return providerBody(fields, body, *d)
	}
	m := decodeDoc(body)
	if m == nil {
		return nil, errors.New("Expected a JSON object for this inference operation")
	}
	stripBilling(m)
	if d.requestModel != "" {
		m["model"] = d.requestModel
	}
	u, err := url.Parse(d.target)
	if err != nil {
		return nil, errors.New("Invalid provider endpoint")
	}
	azureClaude := strings.HasSuffix(pinned, "/anthropic/v1/messages")
	if match := azureNativeMessages.FindStringSubmatch(u.Path); len(match) > 0 {
		u.Path = "/anthropic/v1/messages"
		d.azureModel = match[1]
	}
	toNative := claudeEndpoint || (native && !strings.HasSuffix(pinned, "/chat/completions") && !strings.HasSuffix(pinned, "/responses")) || (messages && strings.EqualFold(d.cloudKind, "logos") && pinned == "")
	if toNative {
		if !strings.HasSuffix(u.Path, "/messages") {
			u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/"+op) + "/messages"
		}
		if op == "messages/count_tokens" {
			u.Path += "/count_tokens"
			d.dialect = countMessages
		} else if !messages {
			d.dialect = fromMessages
			m = toMessages(m)
		} else {
			d.dialect = nativeMessages
		}
		if d.extraHeaders == nil {
			d.extraHeaders = make(http.Header)
		}
		d.extraHeaders.Set("anthropic-version", configured("LOGOS_ANTHROPIC_VERSION", "2023-06-01"))
		if beta := r.Header.Get("anthropic-beta"); beta != "" {
			d.extraHeaders.Set("anthropic-beta", beta)
		}
		if azureClaude && d.secret != "" {
			d.headerName, d.headerValue = "x-api-key", d.secret
		}
	} else if messages {
		toResponses := strings.HasSuffix(pinned, "/responses") || op == "messages/count_tokens"
		operation := "chat/completions"
		d.dialect = fromChat
		if toResponses {
			operation = "responses"
			d.dialect = fromResponses
		}
		if err := d.prepare(operation, r.URL.RawQuery); err != nil {
			return nil, err
		}
		u, _ = url.Parse(d.target)
		m = fromMessageRequest(m, toResponses, d.name, u)
		if op == "messages/count_tokens" {
			d.dialect = countMessages
			path := strings.TrimRight(u.Path, "/")
			if prefix, chat := strings.CutSuffix(path, "/chat/completions"); chat {
				path = prefix + "/responses"
			}
			u.Path = path + "/input_tokens"
			for _, k := range []string{"max_output_tokens", "stream", "temperature", "top_p", "tool_choice", "reasoning"} {
				delete(m, k)
			}
		}
	} else {
		if d.requestModel != "" {
			fields["model"], _ = json.Marshal(d.requestModel)
			body, _ = json.Marshal(fields)
		}
		return providerBody(fields, body, *d)
	}
	if d.azureModel != "" {
		m["model"] = d.azureModel
	}
	d.target = u.String()
	return json.Marshal(m)
}
func endpointPath(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Path
}

func rewriteMultipartFields(ct string, body []byte, updates map[string]string) ([]byte, error) {
	if len(updates) == 0 {
		return body, nil
	}
	_, params, err := mime.ParseMediaType(ct)
	if err != nil {
		return nil, err
	}
	rd := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err = w.SetBoundary(params["boundary"]); err != nil {
		return nil, err
	}
	for {
		p, err := rd.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		part, err := w.CreatePart(p.Header)
		if err != nil {
			return nil, err
		}
		if value, replace := updates[p.FormName()]; replace && p.FileName() == "" {
			delete(updates, p.FormName())
			_, err = io.WriteString(part, value)
		} else {
			_, err = io.Copy(part, p)
		}
		if err != nil {
			return nil, err
		}
	}
	for name, value := range updates {
		if err := w.WriteField(name, value); err != nil {
			return nil, err
		}
	}
	if err = w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
