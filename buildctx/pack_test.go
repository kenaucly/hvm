package buildctx

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tarNames returns every header name in the archive read from r.
func tarNames(t *testing.T, r io.Reader) []string {
	t.Helper()
	var names []string
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		require.NoError(t, err)
		names = append(names, h.Name)
	}
}

// writeFile creates rel under dir with content and mode, creating parents.
func writeFile(t *testing.T, dir, rel, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), mode))
	require.NoError(t, os.Chmod(p, mode))
}

func TestPackHonoursDockerignore(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) { writeFile(t, dir, rel, content, 0o644) }
	write(".dockerignore", "*.log\nnode_modules\n!important.log\n")
	write("Dockerfile.hvm", "FROM ubuntu:24.04\n")
	write("b.log", "")
	write("important.log", "")
	write("node_modules/x.js", "")
	write("sub/c.log", "")
	require.NoError(t, os.Symlink("Dockerfile.hvm", filepath.Join(dir, "df")))
	var buf bytes.Buffer
	require.NoError(t, Pack(dir, &buf))
	assert.ElementsMatch(t, []string{".dockerignore", "Dockerfile.hvm", "important.log", "sub", "sub/c.log", "df"}, tarNames(t, &buf))
}

func TestPackSkipsIgnoredDirectoryWithoutNegation(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, ".dockerignore", ".dockerignore\nnode_modules\n", 0o644)
	writeFile(t, dir, "Dockerfile.hvm", "FROM ubuntu:24.04\n", 0o644)
	writeFile(t, dir, "node_modules/x.js", "", 0o644)
	var buf bytes.Buffer
	require.NoError(t, Pack(dir, &buf))
	// .dockerignore is kept even when it ignores itself.
	assert.ElementsMatch(t, []string{".dockerignore", "Dockerfile.hvm"}, tarNames(t, &buf))
}

func TestPackExcludes(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a", "", 0o644)
	writeFile(t, dir, "hvm.secrets.yaml", "TOKEN:\n  value: t\n", 0o600)
	writeFile(t, dir, "sub/x", "", 0o644)
	writeFile(t, dir, "sub/mine.yaml", "", 0o600)
	var buf bytes.Buffer
	require.NoError(t, Pack(dir, &buf, filepath.Join(dir, "hvm.secrets.yaml"), filepath.Join(dir, "sub", "mine.yaml")))
	assert.ElementsMatch(t, []string{"a", "sub", "sub/x"}, tarNames(t, &buf))
}

// A file hard-linked into the context under another name is the excluded
// file all the same.
func TestPackExcludesHardLink(t *testing.T) {
	secrets := filepath.Join(t.TempDir(), "secrets.yaml")
	require.NoError(t, os.WriteFile(secrets, []byte("TOKEN:\n  value: t\n"), 0o600))
	dir := t.TempDir()
	writeFile(t, dir, "a", "", 0o644)
	require.NoError(t, os.Link(secrets, filepath.Join(dir, "s.yaml")))
	var buf bytes.Buffer
	require.NoError(t, Pack(dir, &buf, secrets))
	assert.ElementsMatch(t, []string{"a"}, tarNames(t, &buf))
}

// An exclude path that does not exist leaves out nothing.
func TestPackExcludeMissingIgnored(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a", "", 0o644)
	writeFile(t, dir, "sub/x", "", 0o644)
	var buf bytes.Buffer
	require.NoError(t, Pack(dir, &buf, filepath.Join(dir, "nope.yaml"), ""))
	assert.ElementsMatch(t, []string{"a", "sub", "sub/x"}, tarNames(t, &buf))
}

// An excluded path that is a symlink in the context leaves out both the
// link and its target.
func TestPackExcludesSymlinkAndTarget(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a", "", 0o644)
	writeFile(t, dir, "real.yaml", "TOKEN:\n  value: t\n", 0o600)
	require.NoError(t, os.Symlink("real.yaml", filepath.Join(dir, "hvm.secrets.yaml")))
	var buf bytes.Buffer
	require.NoError(t, Pack(dir, &buf, filepath.Join(dir, "hvm.secrets.yaml")))
	assert.ElementsMatch(t, []string{"a"}, tarNames(t, &buf))
}

// An excluded path is left out even when .dockerignore negates it.
func TestPackExcludeBeatsDockerignore(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, ".dockerignore", "*\n!hvm.secrets.yaml\n", 0o644)
	writeFile(t, dir, "hvm.secrets.yaml", "", 0o600)
	var buf bytes.Buffer
	require.NoError(t, Pack(dir, &buf, filepath.Join(dir, "hvm.secrets.yaml")))
	assert.ElementsMatch(t, []string{".dockerignore"}, tarNames(t, &buf))
}

func TestPackThenExtractRoundTrip(t *testing.T) {
	src := t.TempDir()
	writeFile(t, src, "Dockerfile.hvm", "FROM ubuntu:24.04\n", 0o644)
	writeFile(t, src, "bin/run.sh", "#!/bin/sh\n", 0o755)
	require.NoError(t, os.Symlink("bin/run.sh", filepath.Join(src, "link")))
	var buf bytes.Buffer
	require.NoError(t, Pack(src, &buf))
	dst := t.TempDir()
	require.NoError(t, Extract(&buf, dst, 1<<20))
	info, err := os.Stat(filepath.Join(dst, "bin", "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	b, err := os.ReadFile(filepath.Join(dst, "Dockerfile.hvm"))
	require.NoError(t, err)
	assert.Equal(t, "FROM ubuntu:24.04\n", string(b))
	target, _ := os.Readlink(filepath.Join(dst, "link"))
	assert.Equal(t, "bin/run.sh", target)
}
