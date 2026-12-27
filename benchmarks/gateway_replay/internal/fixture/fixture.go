// Package fixture encodes synthetic completion sizes and latencies for the replay.
package fixture

import (
	"fmt"
	"strings"
)

type Spec struct {
	ID, Input, Output, HoldMS, FirstMS int
	Fail                               bool
	FailHTTP                           int
}

func (s Spec) Prompt() string {
	prefix := fmt.Sprintf("fixture %d %d %d %d %d %t\n", s.ID, s.Input, s.Output, s.HoldMS, s.FirstMS, s.Fail)
	if s.Fail && s.FailHTTP == 429 {
		prefix = strings.TrimSuffix(prefix, "\n") + " 429\n"
	}
	return prefix + strings.Repeat("abc ", s.Input)
}
func (s Spec) Status() int {
	if !s.Fail {
		return 200
	}
	if s.FailHTTP == 429 {
		return 429
	}
	return 503
}
func Parse(prompt string) (Spec, error) {
	var s Spec
	prefix, _, ok := strings.Cut(prompt, "\n")
	if !ok {
		return s, fmt.Errorf("missing fixture metadata")
	}
	if strings.HasSuffix(prefix, " 429") {
		s.FailHTTP = 429
	}
	_, err := fmt.Sscanf(prefix, "fixture %d %d %d %d %d %t", &s.ID, &s.Input, &s.Output, &s.HoldMS, &s.FirstMS, &s.Fail)
	if err == nil && (s.Output > 200000 || s.Output < 0 || s.Input < 0 || s.Input > 1000000 || s.HoldMS > 600000 || s.HoldMS < 0 || s.FirstMS < 0 || s.FirstMS > s.HoldMS || len(prompt) != len(prefix)+1+4*s.Input) {
		err = fmt.Errorf("invalid fixture sizes")
	}
	return s, err
}
