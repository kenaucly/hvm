//go:build linux

// Package scripts_test runs the shell tests of the release scripts under go test.
package scripts_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// statSources stats every file release.sh packs or builds from: each *.go
// file in the repository, go.mod, go.sum, contrib/hvmd.service,
// docs/INSTALL.md and the two skill files. go test's cache then reruns
// TestRelease when a source changes. It skips dist/ and .git/.
func statSources(t *testing.T) {
	t.Helper()
	for _, name := range []string{"go.mod", "go.sum", "contrib/hvmd.service", "docs/INSTALL.md", "skills/hvm/SKILL.md", "skills/hvm/reference.md"} {
		if _, err := os.Stat(filepath.Join("..", name)); err != nil {
			t.Fatal(err)
		}
	}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == filepath.Join("..", "dist") || path == filepath.Join("..", ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") {
			_, err := os.Stat(path)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRelease(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-builds seven binaries")
	}
	statSources(t)
	runScript(t, "release_test.sh")
}
