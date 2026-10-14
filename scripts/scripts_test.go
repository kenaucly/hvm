//go:build linux

// Package scripts_test runs the shell tests of the release scripts under go test.
package scripts_test

import (
	"os/exec"
	"testing"
)

// runScript runs scripts/NAME from the repository root and fails with its output.
func runScript(t *testing.T, name string) {
	t.Helper()
	cmd := exec.Command("sh", "scripts/"+name)
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, out)
	}
}

func TestInstallReleasePreflight(t *testing.T) { runScript(t, "install_release_test.sh") }

func TestRelease(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-builds seven binaries")
	}
	runScript(t, "release_test.sh")
}
