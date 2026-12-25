package credentials

import (
	"crypto/hmac"
	"strconv"
	"strings"
)

// SelectionHeader identifies a request re-entering the gateway after model
// selection. It grants no access. The gateway still authenticates the caller
// and checks the chosen deployment before honoring this compatibility flag.
const SelectionHeader = "X-Logos-Internal-Selected-Model"

func SelectionTag(key int, model, secret string) string {
	if key <= 0 || model == "" || strings.TrimSpace(secret) == "" {
		return ""
	}
	return mac("selected-model:"+strconv.Itoa(key)+":"+model, secret)
}

func Selected(tag string, key int, model, secret string) bool {
	return tag != "" && hmac.Equal([]byte(tag), []byte(SelectionTag(key, model, secret)))
}
