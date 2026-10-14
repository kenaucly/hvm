//go:build linux

// Package scripts_test runs the shell tests of the release scripts under go test.
package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// runScript runs scripts/NAME from the repository root and fails with its output.
// It stats NAME and every scripts/*.sh first, so go test's cache, which keys
// on the files the test stats, is invalidated when a script changes.
func runScript(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Stat(name); err != nil {
		t.Fatal(err)
	}
	shs, err := filepath.Glob("../scripts/*.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, sh := range shs {
		if _, err := os.Stat(sh); err != nil {
			t.Fatal(err)
		}
	}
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
