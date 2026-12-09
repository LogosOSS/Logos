//go:build !linux

package main

import "errors"

func rebootHost() error { return errors.New("GPU host reboot requires Linux") }
