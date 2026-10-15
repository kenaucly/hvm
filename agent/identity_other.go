//go:build !linux

package agent

import (
	"errors"
	"runtime"
)

// setHostname fails: the agent sets the hostname only on Linux.
func setHostname(string) error { return errors.New("unsupported on " + runtime.GOOS) }
