// Package vmunit runs each VM as a transient systemd unit and observes it,
// issuing systemd-run and systemctl through run.Runner.
package vmunit

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/kenaucly/hvm/internal/run"
)

// UnitName returns the bare unit name for VM id, without ".service".
func UnitName(id string) string {
	return "hvm-vm-" + id
}

// Spec describes a transient unit to launch.
type Spec struct {
	Unit        string   // from UnitName
	Description string   // the unit's Description= property
	ConsoleLog  string   // absolute path for StandardOutput=append:
	Argv        []string // jailer argv plus Firecracker's own flags
}

// Launch starts s.Argv as the transient unit s.Unit. The unit's stdout and
// stderr are appended to s.ConsoleLog. The unit is not collected on exit, so
// a failed unit stays loaded for GetStatus until ResetFailed unloads it.
func Launch(ctx context.Context, r run.Runner, s Spec) error {
	args := []string{
		"--unit=" + s.Unit,
		"--quiet",
		"--property=StandardInput=null",
		"--property=StandardOutput=append:" + s.ConsoleLog,
		"--property=StandardError=inherit",
		// The umask also makes Firecracker's API socket 0700, which is
		// what keeps other local users from driving the VMM.
		"--property=UMask=0077",
		"--property=Description=" + s.Description,
	}
	return r.Run(ctx, "systemd-run", append(args, s.Argv...)...)
}

// Status is a unit's state as reported by systemctl show.
type Status struct {
	Loaded      bool   // LoadState != "not-found" and != ""
	Active      bool   // ActiveState is "active" or "activating"
	ActiveState string // "inactive" when systemctl printed nothing
	SubState    string
	Result      string
	MainPID     int
	ExitStatus  int // ExecMainStatus
}

// GetStatus reports the state of the bare-named unit. A unit systemd does not
// know is reported as not loaded and inactive, not as an error.
func GetStatus(ctx context.Context, r run.Runner, unit string) (Status, error) {
	out, err := r.Output(ctx, "systemctl", "show",
		"-p", "LoadState", "-p", "ActiveState", "-p", "SubState",
		"-p", "MainPID", "-p", "ExecMainStatus", "-p", "Result", unit+".service")
	if err != nil {
		return Status{}, err
	}
	var s Status
	var loadState string
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch key {
		case "LoadState":
			loadState = value
		case "ActiveState":
			s.ActiveState = value
		case "SubState":
			s.SubState = value
		case "Result":
			s.Result = value
		case "MainPID", "ExecMainStatus":
			n, err := strconv.Atoi(value)
			if err != nil {
				return Status{}, fmt.Errorf("vmunit: parse %s=%s: %w", key, value, err)
			}
			if key == "MainPID" {
				s.MainPID = n
			} else {
				s.ExitStatus = n
			}
		}
	}
	if s.ActiveState == "" {
		s.ActiveState = "inactive"
	}
	s.Loaded = loadState != "" && loadState != "not-found"
	s.Active = s.ActiveState == "active" || s.ActiveState == "activating"
	return s, nil
}

// Kill sends SIGKILL to every process of the bare-named unit.
func Kill(ctx context.Context, r run.Runner, unit string) error {
	return r.Run(ctx, "systemctl", "kill", "--signal=KILL", unit+".service")
}

// ResetFailed clears the bare-named unit's failed state, unloading a unit
// that is no longer running.
func ResetFailed(ctx context.Context, r run.Runner, unit string) error {
	return r.Run(ctx, "systemctl", "reset-failed", unit+".service")
}
