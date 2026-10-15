package agent

import "golang.org/x/sys/unix"

// setHostname sets the kernel hostname: sethostname(2).
func setHostname(name string) error { return unix.Sethostname([]byte(name)) }
