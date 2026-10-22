package buildctx

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// treeDir writes files, each with mode 0o644, and links, each a symlink to
// its value, under a fresh t.TempDir and returns it. Every directory is left
// with mode 0o755 whatever the umask.
func treeDir(t *testing.T, files, links map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		writeFile(t, dir, rel, content, 0o644)
	}
	for rel, target := range links {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.Symlink(target, p))
	}
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == dir {
			return err
		}
		return os.Chmod(p, 0o755)
	}))
	return dir
}

// packDir runs Pack on dir and returns the stream.
func packDir(t *testing.T, dir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, Pack(dir, &buf))
	return buf.Bytes()
}

// packTree writes a tree as treeDir does and returns what Pack makes of it.
func packTree(t *testing.T, files, links map[string]string) []byte {
	t.Helper()
	return packDir(t, treeDir(t, files, links))
}

// digestOf returns the digest of b with dockerfile, failing the test on error.
func digestOf(t *testing.T, b []byte, dockerfile string) string {
	t.Helper()
	d, err := Digest(bytes.NewReader(b), dockerfile)
	require.NoError(t, err)
	return d
}

var (
	baseFiles = map[string]string{"Dockerfile.hvm": "FROM ubuntu:24.04\n", "dir/a.txt": "a\n"}
	baseLinks = map[string]string{"dir/l": "a.txt"}
)

func TestDigestIsStableAcrossMtimesAndWriters(t *testing.T) {
	dir := treeDir(t, baseFiles, baseLinks)
	first := digestOf(t, packDir(t, dir), "Dockerfile.hvm")
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "dir", "a.txt"), old, old))
	assert.Equal(t, first, digestOf(t, packDir(t, dir), "Dockerfile.hvm"))

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	for _, h := range []*tar.Header{
		{Name: "Dockerfile.hvm", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(baseFiles["Dockerfile.hvm"]))},
		{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "dir/a.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(baseFiles["dir/a.txt"]))},
		{Name: "dir/l", Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: "a.txt"},
	} {
		h.Uid, h.Gid, h.Uname, h.ModTime = 1000, 1000, "x", now
		require.NoError(t, tw.WriteHeader(h))
		if h.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(baseFiles[h.Name]))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	assert.Equal(t, first, digestOf(t, buf.Bytes(), "Dockerfile.hvm"))
}

func TestDigestChanges(t *testing.T) {
	base := digestOf(t, packTree(t, baseFiles, baseLinks), "Dockerfile.hvm")
	for _, tc := range []struct {
		name       string
		stream     func(t *testing.T) []byte
		dockerfile string
	}{
		{"content", func(t *testing.T) []byte {
			return packTree(t, map[string]string{"Dockerfile.hvm": "FROM ubuntu:24.04\n", "dir/a.txt": "b\n"}, baseLinks)
		}, "Dockerfile.hvm"},
		{"chmod", func(t *testing.T) []byte {
			dir := treeDir(t, baseFiles, baseLinks)
			require.NoError(t, os.Chmod(filepath.Join(dir, "dir", "a.txt"), 0o755))
			return packDir(t, dir)
		}, "Dockerfile.hvm"},
		{"rename", func(t *testing.T) []byte {
			return packTree(t, map[string]string{"Dockerfile.hvm": "FROM ubuntu:24.04\n", "dir/b.txt": "a\n"}, baseLinks)
		}, "Dockerfile.hvm"},
		{"symlink", func(t *testing.T) []byte {
			return packTree(t, baseFiles, map[string]string{"dir/l": "../Dockerfile.hvm"})
		}, "Dockerfile.hvm"},
		{"dockerfile", func(t *testing.T) []byte {
			return packTree(t, baseFiles, baseLinks)
		}, "dir/a.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.NotEqual(t, base, digestOf(t, tc.stream(t), tc.dockerfile))
		})
	}
}

func TestDigestFormat(t *testing.T) {
	d := digestOf(t, packTree(t, baseFiles, baseLinks), "Dockerfile.hvm")
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, d)

	var empty bytes.Buffer
	require.NoError(t, tar.NewWriter(&empty).Close())
	sum := sha256.Sum256([]byte("dockerfile\x00Dockerfile.hvm\n"))
	assert.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), digestOf(t, empty.Bytes(), "Dockerfile.hvm"))
}

func TestExtractDigestMatchesDigest(t *testing.T) {
	b := packTree(t, baseFiles, baseLinks)
	want := digestOf(t, b, "Dockerfile.hvm")
	got := t.TempDir()
	d, err := ExtractDigest(bytes.NewReader(b), got, 1<<20, "Dockerfile.hvm")
	require.NoError(t, err)
	assert.Equal(t, want, d)

	ref := t.TempDir()
	require.NoError(t, Extract(bytes.NewReader(b), ref, 1<<20))
	assert.Equal(t, treeListing(t, ref), treeListing(t, got))
}

func TestExtractDigestSizeCap(t *testing.T) {
	big := strings.Repeat("x", 600)
	_, err := ExtractDigest(tarOf(t, entry{name: "a", typ: tar.TypeReg, content: big}, entry{name: "b", typ: tar.TypeReg, content: big}), t.TempDir(), 1000, "D")
	assert.ErrorIs(t, err, ErrTooLarge)
}

func TestDigestRejectsNonTar(t *testing.T) {
	_, err := Digest(strings.NewReader("not a tar"), "D")
	assert.ErrorContains(t, err, "buildctx:")
}

func TestDigestRejectsWhatExtractRejects(t *testing.T) {
	for name, r := range map[string]func() *bytes.Buffer{
		"escape": func() *bytes.Buffer { return tarBuf(t, entry{name: "../x", typ: tar.TypeReg, content: "x"}) },
		"fifo":   func() *bytes.Buffer { return tarBuf(t, entry{name: "f", typ: tar.TypeFifo}) },
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Digest(r(), "D")
			assert.ErrorContains(t, err, "buildctx:")
			_, err = ExtractDigest(r(), t.TempDir(), 1<<20, "D")
			assert.ErrorContains(t, err, "buildctx:")
		})
	}
}

// tarBuf is tarOf as a buffer.
func tarBuf(t *testing.T, entries ...entry) *bytes.Buffer {
	t.Helper()
	return tarOf(t, entries...).(*bytes.Buffer)
}

// treeListing describes every entry under dir, one line each, with its
// type, permission bits and either its content or its link target.
func treeListing(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		line := rel + " " + info.Mode().String()
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			line += " -> " + target
		case info.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			line += " " + string(b)
		}
		out = append(out, line)
		return nil
	}))
	return out
}
