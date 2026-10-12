package buildctx

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type entry struct {
	name, link, content string
	typ                 byte
	mode                int64
}

// tarOf builds an in-memory tar of entries. Size is len(content); the mode
// defaults to 0o644, or 0o755 for directories.
func tarOf(t *testing.T, entries ...entry) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
			if e.typ == tar.TypeDir {
				mode = 0o755
			}
		}
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     e.name,
			Linkname: e.link,
			Typeflag: e.typ,
			Mode:     mode,
			Size:     int64(len(e.content)),
		}))
		_, err := tw.Write([]byte(e.content))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return &buf
}

func TestExtractRoundTrip(t *testing.T) {
	dir := t.TempDir()
	err := Extract(tarOf(t,
		entry{name: "sub", typ: tar.TypeDir},
		entry{name: "sub/run.sh", typ: tar.TypeReg, content: "#!/bin/sh\n", mode: 0o755},
		entry{name: "Dockerfile.hvm", typ: tar.TypeReg, content: "FROM ubuntu:24.04\n"},
		entry{name: "link", typ: tar.TypeSymlink, link: "sub/run.sh"},
	), dir, 1<<20)
	require.NoError(t, err)
	b, err := os.ReadFile(filepath.Join(dir, "sub", "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\n", string(b))
	info, _ := os.Stat(filepath.Join(dir, "sub", "run.sh"))
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	target, err := os.Readlink(filepath.Join(dir, "link"))
	require.NoError(t, err)
	assert.Equal(t, "sub/run.sh", target)
}

func TestExtractCreatesUnlistedParents(t *testing.T) {
	dir := t.TempDir()
	err := Extract(tarOf(t,
		entry{name: "a/b/c.txt", typ: tar.TypeReg, content: "c"},
		entry{name: "x/y/link", typ: tar.TypeSymlink, link: "../../a/b/c.txt"},
	), dir, 1<<20)
	require.NoError(t, err)
	b, err := os.ReadFile(filepath.Join(dir, "x", "y", "link"))
	require.NoError(t, err)
	assert.Equal(t, "c", string(b))
}

func TestExtractRejectsEscapingPaths(t *testing.T) {
	for _, name := range []string{"../x", "/etc/passwd", "a/../../x", ""} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "ctx")
			require.NoError(t, os.Mkdir(dir, 0o755))
			err := Extract(tarOf(t, entry{name: name, typ: tar.TypeReg, content: "x"}), dir, 1<<20)
			assert.ErrorContains(t, err, "path escapes the context")
			assert.NoFileExists(t, filepath.Join(parent, "x"))
		})
	}
}

func TestExtractRejectsDuplicateFile(t *testing.T) {
	err := Extract(tarOf(t,
		entry{name: "a", typ: tar.TypeReg, content: "1"},
		entry{name: "a", typ: tar.TypeReg, content: "2"},
	), t.TempDir(), 1<<20)
	require.Error(t, err)
}

func TestExtractRejectsSpecialEntries(t *testing.T) {
	for _, typ := range []byte{tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo} {
		err := Extract(tarOf(t, entry{name: "a", typ: tar.TypeReg, content: "x"}, entry{name: "b", typ: typ, link: "a"}), t.TempDir(), 1<<20)
		assert.ErrorContains(t, err, "unsupported entry type")
	}
}

func TestExtractDoesNotFollowSymlinkOut(t *testing.T) {
	outside := t.TempDir()
	dir := t.TempDir()
	err := Extract(tarOf(t,
		entry{name: "out", typ: tar.TypeSymlink, link: outside},
		entry{name: "out/pwned", typ: tar.TypeReg, content: "x"},
	), dir, 1<<20)
	require.Error(t, err)
	assert.NoFileExists(t, filepath.Join(outside, "pwned"))
	target, err := os.Readlink(filepath.Join(dir, "out"))
	require.NoError(t, err)
	assert.Equal(t, outside, target) // stored verbatim
}

func TestExtractDoesNotWriteThroughSymlinkedFile(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	require.NoError(t, os.WriteFile(victim, []byte("orig"), 0o644))
	dir := t.TempDir()
	err := Extract(tarOf(t,
		entry{name: "f", typ: tar.TypeSymlink, link: victim},
		entry{name: "f", typ: tar.TypeReg, content: "pwned"},
	), dir, 1<<20)
	require.Error(t, err)
	b, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "orig", string(b))
}

func TestExtractSizeCap(t *testing.T) {
	big := strings.Repeat("x", 600)
	err := Extract(tarOf(t, entry{name: "a", typ: tar.TypeReg, content: big}, entry{name: "b", typ: tar.TypeReg, content: big}), t.TempDir(), 1000)
	assert.ErrorIs(t, err, ErrTooLarge)
}
