package nightly

import (
	"bytes"
	"encoding/json"
	"math/big"
	"strings"
)

// JSON settings arrive as normalized Go values, PostgreSQL JSONB and original
// wire numbers. Compare numbers exactly even when one side retained a decimal
// point or exponent. Strings and numbers remain distinct.
func sameJSON(a, b any) bool {
	left, e := json.Marshal(a)
	if e != nil {
		return false
	}
	right, e := json.Marshal(b)
	if e != nil {
		return false
	}
	if bytes.Equal(left, right) {
		return true
	}
	var x, y any
	if decode(left, &x) != nil || decode(right, &y) != nil {
		return false
	}
	return equalValue(x, y)
}

func equalValue(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			other, ok := y[k]
			if !ok || !equalValue(v, other) {
				return false
			}
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equalValue(x[i], y[i]) {
				return false
			}
		}
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		ax, ae := decimalParts(string(x))
		bx, be := decimalParts(string(y))
		return ax == bx && ae.Cmp(be) == 0
	default:
		return a == b
	}
	return true
}

// Keep digits and a decimal exponent separate. Untrusted exponents such as
// 1e999999999 must not allocate an integer proportional to the expanded value.
func decimalParts(s string) (string, *big.Int) {
	exponent := new(big.Int)
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exponent.SetString(s[i+1:], 10)
		s = s[:i]
	}
	digits := strings.TrimPrefix(s, "-")
	point := strings.IndexByte(digits, '.')
	scale := 0
	if point >= 0 {
		scale = point + 1 - len(digits)
		digits = digits[:point] + digits[point+1:]
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return "", new(big.Int)
	}
	significant := strings.TrimRight(digits, "0")
	exponent.Add(exponent, big.NewInt(int64(scale+len(digits)-len(significant))))
	if strings.HasPrefix(s, "-") {
		significant = "-" + significant
	}
	return significant, exponent
}
