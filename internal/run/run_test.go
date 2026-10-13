package run_test

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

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

func TestExecOutputCapturesStdout(t *testing.T) {
	out, err := run.Exec{}.Output(ctx, "sh", "-c", "echo hi; echo noise >&2")
	require.NoError(t, err)
	assert.Equal(t, "hi\n", string(out))
}

func TestExecOutputErrorCarriesStderrTail(t *testing.T) {
	_, err := run.Exec{}.Output(ctx, "sh", "-c", "echo bad >&2; exit 3")
	require.EqualError(t, err, "sh -c echo bad >&2; exit 3: exit status 3: bad")
}

func TestExecCopiesStderr(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, run.Exec{Stderr: &buf}.Run(ctx, "sh", "-c", "echo progress >&2"))
	assert.Equal(t, "progress\n", buf.String())
}

func TestExecErrorWithoutStderrHasNoTrailingColon(t *testing.T) {
	err := run.Exec{}.Run(ctx, "sh", "-c", "exit 2")
	require.EqualError(t, err, "sh -c exit 2: exit status 2")
}

func TestFakeOutputs(t *testing.T) {
	f := &run.Fake{
		Outputs: map[string]string{"systemctl show": "ActiveState=active\n"},
		Fail:    map[string]error{"systemctl kill": errors.New("boom")},
	}
	out, err := f.Output(ctx, "systemctl", "show", "-p", "ActiveState", "x.service")
	require.NoError(t, err)
	assert.Equal(t, "ActiveState=active\n", string(out))
	out, err = f.Output(ctx, "nft", "list")
	require.NoError(t, err)
	assert.Empty(t, out)
	_, err = f.Output(ctx, "systemctl", "kill", "x")
	assert.EqualError(t, err, "boom")
	assert.Equal(t, []string{"systemctl show -p ActiveState x.service", "nft list", "systemctl kill x"}, f.Calls)
}

func TestExecRunCancelledWrapsContextError(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	err := run.Exec{}.Run(cctx, "sh", "-c", "echo going >&2; exec sleep 5")
	require.Error(t, err)
	assert.Less(t, time.Since(start), 3*time.Second)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "sh -c echo going >&2; exec sleep 5: context canceled: ")
	assert.Contains(t, err.Error(), "going", "the stderr tail is kept")
}

func TestExecOutputCancelledWrapsContextError(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := run.Exec{}.Output(cctx, "sleep", "5")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	var exitErr *exec.ExitError
	assert.ErrorAs(t, err, &exitErr, "the command's own error stays in the chain")
}

func TestExecDeadlineWrapsContextError(t *testing.T) {
	dctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	err := run.Exec{}.Run(dctx, "sleep", "5")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestExecCancelDoesNotWaitForOrphans(t *testing.T) {
	run.ShortenWaitDelay(t, 200*time.Millisecond)
	tctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	// The background sleep inherits the pipes and outlives the shell.
	_, err := run.Exec{}.Output(tctx, "sh", "-c", "sleep 5 & sleep 5")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second, "the orphan holding stdout does not hold Output")
}

func TestExecOrphanAfterSuccessIsAnError(t *testing.T) {
	run.ShortenWaitDelay(t, 200*time.Millisecond)
	start := time.Now()
	err := run.Exec{}.Run(ctx, "sh", "-c", "sleep 5 & exit 0")
	require.ErrorIs(t, err, exec.ErrWaitDelay)
	assert.Less(t, time.Since(start), 2*time.Second)
}
