package agent_test

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// needPty skips the test when no pty can be opened here.
func needPty(t *testing.T) {
	t.Helper()
	f, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no pty:", err)
	}
	f.Close()
}

// needStty skips the test without a pty or without stty.
func needStty(t *testing.T) {
	t.Helper()
	needPty(t)
	if _, err := exec.LookPath("stty"); err != nil {
		t.Skip("stty not found:", err)
	}
}

func TestPtySizeAndResize(t *testing.T) {
	needStty(t)
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "stty size; read x; stty size"}, User: self(t), Pty: true, Term: "xterm", Rows: 30, Cols: 100})
	out := bufio.NewReader(p.Stdout())
	line, _ := out.ReadString('\n')
	assert.Equal(t, "30 100\r\n", line)
	require.NoError(t, p.Resize(40, 120))
	_, err := p.Stdin().Write([]byte("\n"))
	require.NoError(t, err)
	_, _ = out.ReadString('\n') // the echoed newline
	line, _ = out.ReadString('\n')
	assert.Equal(t, "40 120\r\n", line)
	code, err := p.Wait()
	require.NoError(t, err)
	assert.Equal(t, 0, code)
}

func TestPtyZeroSizeIs24By80(t *testing.T) {
	needStty(t)
	p := start(t, wire.ExecRequest{Argv: []string{"stty", "size"}, User: self(t), Pty: true})
	out, _ := io.ReadAll(p.Stdout())
	assert.Equal(t, "24 80\r\n", string(out))
	_, _ = p.Wait()
}

func TestPtyExitCodeAndEIOIsClean(t *testing.T) {
	needPty(t)
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "echo hi; exit 3"}, User: self(t), Pty: true})
	out, err := io.ReadAll(p.Stdout())
	assert.NoError(t, err, "EIO after the child exited is the end of output, not an error")
	assert.Equal(t, "hi\r\n", string(out))
	code, err := p.Wait()
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	_, err = p.Stderr().Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF)
}

func TestPtyTermAndInputEcho(t *testing.T) {
	needPty(t)
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "echo $TERM; cat"}, User: self(t), Pty: true, Term: "screen"})
	out := bufio.NewReader(p.Stdout())
	line, _ := out.ReadString('\n')
	assert.Equal(t, "screen\r\n", line)
	_, err := p.Stdin().Write([]byte("abc\n"))
	require.NoError(t, err)
	line, _ = out.ReadString('\n')
	assert.Equal(t, "abc\r\n", line, "the pty echoes what was typed")
	line, _ = out.ReadString('\n')
	assert.Equal(t, "abc\r\n", line, "and cat prints it")
	require.NoError(t, p.Stdin().Close(), "Close on a pty stdin is a no-op")
	require.NoError(t, p.Signal(syscall.SIGKILL))
	code, _ := p.Wait()
	assert.Equal(t, 137, code)
}

func TestPtyDefaultTermIsXterm(t *testing.T) {
	needPty(t)
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "echo $TERM"}, User: self(t), Pty: true})
	out, _ := io.ReadAll(p.Stdout())
	assert.Equal(t, "xterm\r\n", string(out))
	_, _ = p.Wait()
}

func TestPtySignalReachesForegroundGroup(t *testing.T) {
	needPty(t)
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "sleep 30; echo survived"}, User: self(t), Pty: true})
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, p.Signal(syscall.SIGINT)) // sh is non-interactive: sleep is in sh's own group, which is the foreground group
	out, _ := io.ReadAll(p.Stdout())
	assert.NotContains(t, string(out), "survived")
	_, _ = p.Wait()
}

func TestPtyWaitClosesMasterHeldByEscapedChild(t *testing.T) {
	needPty(t)
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not found:", err)
	}
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "setsid sleep 5 & echo started; wait"}, User: self(t), Pty: true})
	buf := make([]byte, len("started\r\n"))
	_, err := io.ReadFull(p.Stdout(), buf)
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond) // let setsid move the child out of the group
	require.NoError(t, p.Signal(syscall.SIGKILL))
	code, err := p.Wait()
	require.NoError(t, err)
	assert.Equal(t, 137, code)
	done := make(chan error, 1)
	go func() { _, err := p.Stdout().Read(make([]byte, 1)); done <- err }()
	select {
	case err := <-done:
		assert.Error(t, err, "the read ended although the escaped sleep still holds the slave")
	case <-time.After(2 * time.Second):
		t.Fatal("Stdout read did not end within 2s of Wait")
	}
}
