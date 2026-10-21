//go:build !linux

package agent

import (
	"errors"
	"runtime"
)

// errFreezeUnsupported is what fsIoctl returns where the agent cannot freeze.
var errFreezeUnsupported = errors.New("freeze: unsupported on " + runtime.GOOS)

// fsSync does nothing: the agent freezes only on Linux, and fsIoctl fails.
func fsSync() {}

// fsIoctl fails: the agent freezes only on Linux.
func fsIoctl(string, uint) error { return errFreezeUnsupported }

// clockSettime fails: the agent sets the clock only on Linux.
func clockSettime(int64) error { return errFreezeUnsupported }
