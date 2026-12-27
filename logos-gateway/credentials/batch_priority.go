package credentials

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// BatchPriorityHeader marks queued batch lines on the gateway-to-orchestrator hop.
// It only lowers queue priority for an independently authenticated key.
const BatchPriorityHeader = "X-Logos-Internal-Batch-Priority"

func BatchPriorityTag(key int, secret string) string {
	if key <= 0 || secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("batch-low:" + strconv.Itoa(key)))
	return hex.EncodeToString(mac.Sum(nil))
}

func IsBatchPriority(tag string, key int, secret string) bool {
	return tag != "" && hmac.Equal([]byte(tag), []byte(BatchPriorityTag(key, secret)))
}
