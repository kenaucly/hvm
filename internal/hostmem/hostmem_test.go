package hostmem_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kenaucly/hvm/internal/hostmem"
)

// write writes content to a file under t.TempDir and returns its path.
func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

func TestMeminfo(t *testing.T) {
	p := write(t, "MemTotal:        7032320 kB\nMemFree:          138240 kB\nMemAvailable:    2246656 kB\n")
	total, avail, err := hostmem.Meminfo(p)
	require.NoError(t, err)
	assert.Equal(t, []int{6867, 2194}, []int{total, avail})
	_, _, err = hostmem.Meminfo(write(t, "MemTotal: 1024 kB\n"))
	assert.EqualError(t, err, "meminfo: no MemAvailable")
	_, _, err = hostmem.Meminfo(filepath.Join(t.TempDir(), "absent"))
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestRssAnon(t *testing.T) {
	p := write(t, "Name:\tfirecracker\nVmRSS:\t  263220 kB\nRssAnon:\t  260744 kB\nRssFile:\t    2460 kB\n")
	mib, err := hostmem.RssAnon(p)
	require.NoError(t, err)
	assert.Equal(t, 254, mib)
	_, err = hostmem.RssAnon(write(t, "Name:\tx\n"))
	assert.EqualError(t, err, "status: no RssAnon")
}

func TestStatusPath(t *testing.T) { assert.Equal(t, "/proc/42/status", hostmem.StatusPath(42)) }
