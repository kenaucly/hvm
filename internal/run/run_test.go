package run_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/internal/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func TestFakeRecordsAndFails(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"ip link del": errors.New("Cannot find device")}}
	require.NoError(t, f.Run(ctx, "ip", "addr", "add", "x"))
	require.Error(t, f.Run(ctx, "ip", "link", "del", "hvm0"))
	assert.Equal(t, []string{"ip addr add x", "ip link del hvm0"}, f.Calls)
}

func TestFakeWithNilFailNeverFails(t *testing.T) {
	f := &run.Fake{}
	require.NoError(t, f.Run(ctx, "true"))
	assert.Equal(t, []string{"true"}, f.Calls)
}

func TestExecWritesStdout(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, run.Exec{Stdout: &out}.Run(ctx, "sh", "-c", "echo hello"))
	assert.Equal(t, "hello\n", out.String())
}

func TestExecErrorIncludesStderrTail(t *testing.T) {
	// 5000 'a' bytes then a marker: only the last 4 KiB may appear in the error.
	script := `printf 'a%.0s' $(seq 5000) >&2; echo MARKER >&2; exit 3`
	err := run.Exec{}.Run(ctx, "sh", "-c", script)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MARKER")
	assert.Contains(t, err.Error(), "sh -c")
	assert.Less(t, strings.Count(err.Error(), "a"), 4096+100)
}
