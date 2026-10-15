//go:build !linux

package agent

// fsSync does nothing: the agent freezes only on Linux, and fsIoctl fails.
func fsSync() {}

// fsIoctl fails: the agent freezes only on Linux.
func fsIoctl(string, uint) error { return errUnsupported }
