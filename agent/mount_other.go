//go:build !linux

package agent

import "io"

// resolveLabel fails: the agent mounts only on Linux.
func resolveLabel(string) (string, error) { return "", errUnsupported }

// openMountinfo fails: the agent mounts only on Linux.
func openMountinfo() (io.ReadCloser, error) { return nil, errUnsupported }

// mountExt4 fails: the agent mounts only on Linux.
func mountExt4(string, string) error { return errUnsupported }
