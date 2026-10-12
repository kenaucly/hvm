package main

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConsolePassesBytesUntilEscape(t *testing.T) {
	escapes := 0
	c := &console{r: strings.NewReader("ls\x03\r\x1dafter"), onEscape: func() { escapes++ }}

	got, err := io.ReadAll(c)

	require.NoError(t, err)
	assert.Equal(t, "ls\x03\r", string(got), "Ctrl-C and everything before Ctrl-] pass through")
	assert.Equal(t, 1, escapes)
}

func TestConsoleEscapesOnlyOnce(t *testing.T) {
	escapes := 0
	c := &console{r: strings.NewReader("\x1d"), onEscape: func() { escapes++ }}
	buf := make([]byte, 8)

	_, err1 := c.Read(buf)
	c.r = strings.NewReader("\x1d")
	_, err2 := c.Read(buf)

	assert.ErrorIs(t, err1, io.EOF)
	assert.ErrorIs(t, err2, io.EOF)
	assert.Equal(t, 1, escapes)
}

func TestParseFlagsRequiresPathsAndMakesThemAbsolute(t *testing.T) {
	_, err := parseFlags([]string{"-f", "hvm.yaml", "--kernel", "vmlinux", "--firecracker", "fc"})
	assert.ErrorContains(t, err, "-jailer is required")

	f, err := parseFlags([]string{"-f", "hvm.yaml", "--kernel", "/k", "--firecracker", "/fc", "--jailer", "/j"})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(f.specPath, "/"))
	assert.Equal(t, "/var/lib/hvm-spike", f.workdir)
	assert.Equal(t, 0, f.index)
}
