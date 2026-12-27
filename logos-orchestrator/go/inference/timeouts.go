package inference

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A provider's HTTP status takes precedence over its error text. Workers
// can also report command failures without an HTTP response.
func workerTimedOut(code int, message string) bool {
	if code != 0 {
		return code == http.StatusGatewayTimeout
	}
	lower := strings.ToLower(message)
	return strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out") || strings.Contains(lower, "deadline exceeded")
}

// Seconds accepts numeric deployment settings and the public timeout_s field.
// Reject unrepresentable durations before converting them to nanoseconds.
func Seconds(text string) time.Duration {
	n, e := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if e != nil || !(n > 0) || math.IsInf(n, 0) || n >= float64(math.MaxInt64)/float64(time.Second) {
		return 0
	}
	return max(time.Nanosecond, time.Duration(n*float64(time.Second)))
}
func requestTimeout(v any) time.Duration {
	switch n := v.(type) {
	case json.Number:
		return Seconds(n.String())
	case string:
		return Seconds(n)
	default:
		return 0
	}
}
