package systemone

import (
	"encoding/json"
	"errors"
	"logos.local/orchestrator/internal/pythonjson"
)

func text(raw json.RawMessage, free bool) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if raw[0] == '"' {
		var s string
		err := json.Unmarshal(raw, &s)
		return s, err
	}
	if !free && raw[0] != '[' && raw[0] != '{' {
		return "", errors.New("expected text or structured JSON")
	}
	return pythonjson.Format(raw, false)
}
