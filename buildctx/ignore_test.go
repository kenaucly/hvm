package buildctx

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIgnored(t *testing.T) {
	cases := []struct {
		patterns []string
		rel      string
		want     bool
	}{
		{[]string{"*.log"}, "b.log", true},
		{[]string{"*.log"}, "sub/c.log", false},
		{[]string{"**/*.log"}, "sub/c.log", true},
		{[]string{"**/*.log"}, "c.log", true},
		{[]string{"node_modules"}, "node_modules/x/y.js", true},
		{[]string{"build", "!build/keep.txt"}, "build/keep.txt", false},
		{[]string{"build", "!build/keep.txt"}, "build/other.txt", true},
		{[]string{"/abs.txt"}, "abs.txt", true},
		{[]string{"?.txt"}, "a.txt", true},
		{[]string{"?.txt"}, "ab.txt", false},
		{nil, "anything", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, Ignored(c.patterns, c.rel), "%v %q", c.patterns, c.rel)
	}
}

func TestReadIgnore(t *testing.T) {
	dir := t.TempDir()
	got, err := ReadIgnore(dir)
	require.NoError(t, err)
	assert.Nil(t, got)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("# comment\n\n*.log\n/build\n!build/keep.txt\n"), 0o644))
	got, err = ReadIgnore(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"*.log", "build", "!build/keep.txt"}, got)
}
