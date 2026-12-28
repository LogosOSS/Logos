// Package pythonjson renders JSON like Python for persisted checksums and model prompts.
package pythonjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Selection labels keep their incoming order: A and B address different model tokens.
type Object struct {
	Keys   []string
	Values map[string]json.RawMessage
}

func Members(raw json.RawMessage) (Object, error) {
	out := Object{Values: map[string]json.RawMessage{}}
	d := json.NewDecoder(bytes.NewReader(raw))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return out, errors.New("expected an object")
	}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return out, err
		}
		key, ok := k.(string)
		if !ok {
			return out, errors.New("expected a property name")
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return out, err
		}
		if _, exists := out.Values[key]; !exists {
			out.Keys = append(out.Keys, key)
		}
		out.Values[key] = value
	}
	if _, err := d.Token(); err != nil {
		return out, err
	}
	if d.Decode(new(any)) != io.EOF {
		return out, errors.New("unexpected trailing data")
	}
	return out, nil
}
func quoted(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 32 {
				b.WriteString(`\u00`)
				const hex = "0123456789abcdef"
				b.WriteByte(hex[r>>4])
				b.WriteByte(hex[r&15])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// Python's ensure_ascii=False JSON representation is part of the checkpoint's prompt format.
func Format(raw json.RawMessage, compact bool) (string, error) {
	if len(raw) == 0 {
		return "", errors.New("missing JSON value")
	}
	comma, colon := ", ", ": "
	if compact {
		comma, colon = ",", ":"
	}
	switch raw[0] {
	case '{':
		o, err := Members(raw)
		if err != nil {
			return "", err
		}
		if compact {
			slices.Sort(o.Keys)
		}
		fields := make([]string, 0, len(o.Keys))
		for _, k := range o.Keys {
			val, err := Format(o.Values[k], compact)
			if err != nil {
				return "", err
			}
			fields = append(fields, quoted(k)+colon+val)
		}
		return "{" + strings.Join(fields, comma) + "}", nil
	case '[':
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			return "", err
		}
		parts := make([]string, len(list))
		for i, item := range list {
			v, err := Format(item, compact)
			if err != nil {
				return "", err
			}
			parts[i] = v
		}
		return "[" + strings.Join(parts, comma) + "]", nil
	case '"':
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return "", err
		}
		return quoted(str), nil
	default:
		if !json.Valid(raw) {
			return "", errors.New("invalid JSON value")
		}
		n := string(raw)
		if (n[0] == '-' || n[0] >= '0' && n[0] <= '9') && strings.ContainsAny(n, ".eE") {
			value, err := strconv.ParseFloat(n, 64)
			if err != nil && !math.IsInf(value, 0) {
				return "", err
			}
			if math.IsInf(value, 1) {
				return "Infinity", nil
			}
			if math.IsInf(value, -1) {
				return "-Infinity", nil
			}
			abs := math.Abs(value)
			if abs >= 1e16 || abs != 0 && abs < 1e-4 {
				return strconv.FormatFloat(value, 'e', -1, 64), nil
			}
			n = strconv.FormatFloat(value, 'f', -1, 64)
			if !strings.Contains(n, ".") {
				n += ".0"
			}
		} else if n == "-0" {
			n = "0"
		}
		return n, nil
	}
}
