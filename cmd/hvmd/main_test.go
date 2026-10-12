package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseFlagsDefaults(t *testing.T) {
	c, err := parseFlags(nil)
	require.NoError(t, err)
	assert.Equal(t, "/run/hvm/hvmd.sock", c.socket)
	assert.Equal(t, "/var/lib/hvm", c.dataDir)
	assert.Equal(t, "/opt/hvm/vmlinux", c.kernel)
	assert.Equal(t, "/opt/hvm/bin/firecracker", c.firecracker)
	assert.Equal(t, "/opt/hvm/bin/jailer", c.jailer)
	assert.Equal(t, 2*time.Second, c.pollInterval)
	assert.Equal(t, int64(1<<30), c.maxContext)
	c, err = parseFlags([]string{"--poll-interval", "500ms", "--max-context", "1024"})
	require.NoError(t, err)
	assert.Equal(t, 500*time.Millisecond, c.pollInterval)
	assert.Equal(t, int64(1024), c.maxContext)
}

func TestParseFlagsRejects(t *testing.T) {
	for _, args := range [][]string{
		{"--poll-interval", "0s"},
		{"--poll-interval", "-1s"},
		{"--max-context", "0"},
		{"--max-context", "-5"},
		{"--max-context", "1099511627777"}, // 1<<40 + 1
		{"--poll-interval", "soon"},
		{"--no-such-flag"},
		{"extra"},
	} {
		_, err := parseFlags(args)
		assert.Error(t, err, "%q", args)
	}
}

func TestParseFlagsAcceptsLargestContext(t *testing.T) {
	c, err := parseFlags([]string{"--max-context", "1099511627776"}) // 1<<40
	require.NoError(t, err)
	assert.Equal(t, int64(1<<40), c.maxContext)
}

func TestMaxBody(t *testing.T) {
	assert.Equal(t, int64(1024+128+1<<20), maxBody(1024))
	// The largest context parseFlags accepts leaves room for tar headers
	// without overflowing.
	assert.Equal(t, int64(1<<40+1<<37+1<<20), maxBody(1<<40))
}
