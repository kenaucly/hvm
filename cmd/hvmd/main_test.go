package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/kenaucly/hvm/manager"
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
	assert.Equal(t, "/srv/jailer", c.jailerDir)
	assert.Equal(t, 2*time.Second, c.pollInterval)
	assert.Equal(t, int64(1<<30), c.maxContext)
	assert.Equal(t, manager.Quota{Sessions: 32}, c.quota, "only the session cap by default")
	assert.Equal(t, 0, c.quota.SnapshotGiB, "no snapshot limit by default")
	assert.Equal(t, "/opt/hvm/bin/hvm-agent", c.agent)
	assert.Equal(t, []string{"1.1.1.1"}, c.defaultDNS)
	assert.Equal(t, -1, c.reclaimBelowMiB, "unset: 15% of the host's memory")
	c, err = parseFlags([]string{"--poll-interval", "500ms", "--max-context", "1024",
		"--max-workspaces", "3", "--max-vcpus", "8", "--max-memory-mib", "8192", "--max-disk-gib", "100",
		"--max-sessions", "4", "--agent", "/x"})
	require.NoError(t, err)
	assert.Equal(t, 500*time.Millisecond, c.pollInterval)
	assert.Equal(t, int64(1024), c.maxContext)
	assert.Equal(t, manager.Quota{Workspaces: 3, VCPUs: 8, MemoryMiB: 8192, DiskGiB: 100, SnapshotGiB: 100, Sessions: 4}, c.quota)
	assert.Equal(t, "/x", c.agent)
}

func TestParseFlagsRejects(t *testing.T) {
	for _, args := range [][]string{
		{"--poll-interval", "0s"},
		{"--poll-interval", "-1s"},
		{"--max-context", "0"},
		{"--max-context", "-5"},
		{"--max-context", "1099511627777"}, // 1<<40 + 1
		{"--poll-interval", "soon"},
		{"--max-workspaces", "-1"},
		{"--max-vcpus", "-1"},
		{"--max-memory-mib", "-1"},
		{"--max-disk-gib", "-1"},
		{"--max-sessions", "-1"},
		{"--max-snapshot-gib", "-2"},
		{"--reclaim-below-mib", "-2"},
		{"--no-such-flag"},
		{"extra"},
	} {
		_, err := parseFlags(args)
		assert.Error(t, err, "%q", args)
	}
}

func TestParseFlagsJailerDir(t *testing.T) {
	c, err := parseFlags([]string{"--jailer-dir", "/var/lib/hvm-jail"})
	require.NoError(t, err)
	assert.Equal(t, "/var/lib/hvm-jail", c.jailerDir)
	for _, dir := range []string{"srv/jailer", "./jail", "", "/", "//", "/./"} {
		_, err := parseFlags([]string{"--jailer-dir", dir})
		assert.EqualError(t, err, "--jailer-dir must be an absolute path other than /", "%q", dir)
	}
}

func TestParseFlagsDefaultDNS(t *testing.T) {
	c, err := parseFlags([]string{"--default-dns", "10.0.0.2,10.0.0.3"})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.2", "10.0.0.3"}, c.defaultDNS)
	c, err = parseFlags([]string{"--default-dns", "fd00::53"})
	require.NoError(t, err)
	assert.Equal(t, []string{"fd00::53"}, c.defaultDNS)
	c, err = parseFlags([]string{"--default-dns", " 10.0.0.2 , 10.0.0.3 "})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.2", "10.0.0.3"}, c.defaultDNS, "spaces around an item are trimmed")
	for _, v := range []string{"x", "10.0.0.2,", "", " ", "10.0.0.2, ,10.0.0.3", "10.0.0.2,,10.0.0.3", "dns.google"} {
		_, err := parseFlags([]string{"--default-dns", v})
		assert.EqualError(t, err, fmt.Sprintf("--default-dns: must be a comma-separated list of IP addresses, got %q", v), "%q", v)
	}
}

func TestParseFlagsRejectsSnapshotBelowSentinel(t *testing.T) {
	_, err := parseFlags([]string{"--max-snapshot-gib", "-2"})
	assert.EqualError(t, err, "--max-snapshot-gib must be at least -1")
}

func TestMaxSnapshotGibFollowsDisk(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"--max-disk-gib", "8"}, 8},
		{[]string{"--max-disk-gib", "8", "--max-snapshot-gib", "-1"}, 8},
		{[]string{"--max-disk-gib", "8", "--max-snapshot-gib", "0"}, 0},
		{[]string{"--max-snapshot-gib", "2"}, 2},
	} {
		c, err := parseFlags(tc.args)
		require.NoError(t, err, "%q", tc.args)
		assert.Equal(t, tc.want, c.quota.SnapshotGiB, "%q", tc.args)
	}
}

func TestParseFlagsReclaimBelow(t *testing.T) {
	for _, tc := range []struct {
		arg  string
		want int
	}{{"0", 0}, {"2048", 2048}, {"-1", -1}} {
		c, err := parseFlags([]string{"--reclaim-below-mib", tc.arg})
		require.NoError(t, err, tc.arg)
		assert.Equal(t, tc.want, c.reclaimBelowMiB, tc.arg)
	}
	_, err := parseFlags([]string{"--reclaim-below-mib", "-2"})
	assert.EqualError(t, err, "--reclaim-below-mib must be at least -1")
}

func TestReclaimThreshold(t *testing.T) {
	assert.Equal(t, 1030, reclaimThreshold(-1, 6867), "15% of the host's memory")
	assert.Equal(t, 0, reclaimThreshold(0, 6867), "never")
	assert.Equal(t, 2048, reclaimThreshold(2048, 6867))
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

func TestParseFlagsVersion(t *testing.T) {
	for _, args := range [][]string{
		{"--version"},
		{"--version", "--poll-interval", "0s"}, // version wins over validation
		{"--version", "extra"},
	} {
		c, err := parseFlags(args)
		require.NoError(t, err, "%q", args)
		assert.True(t, c.showVersion, "%q", args)
	}
	c, err := parseFlags(nil)
	require.NoError(t, err)
	assert.False(t, c.showVersion)
}
