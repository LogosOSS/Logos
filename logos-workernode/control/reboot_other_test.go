//go:build !linux

package main

import "testing"

func TestHostRestartUnavailableOnOtherPlatforms(t *testing.T) {
	if err := rebootHost(); err == nil {
		t.Fatal("expected an unsupported platform error")
	}
}
