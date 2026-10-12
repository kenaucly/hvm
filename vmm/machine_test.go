package vmm

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

// fakeJailerEnv makes the test binary act as a jailer that has exec'd into
// Firecracker: see runFakeFirecracker.
const fakeJailerEnv = "HVM_TEST_FAKE_JAILER"

// fakeRejectEnv names an API path the fake Firecracker answers with 400.
const fakeRejectEnv = "HVM_TEST_FAKE_REJECT"

func TestMain(m *testing.M) {
	if os.Getenv(fakeJailerEnv) == "1" {
		runFakeFirecracker(os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

// runFakeFirecracker parses the jailer arguments, serves a minimal Firecracker
// API on the socket inside the jail, echoes one console line to stdout on
// InstanceStart and exits cleanly on SendCtrlAltDel. It never exits on its
// own otherwise, so a test that passes proves Start or Stop ended it.
func runFakeFirecracker(args []string) {
	flags := map[string]string{}
	for i := 0; i+1 < len(args) && args[i] != "--"; i += 2 {
		flags[args[i]] = args[i+1]
	}
	sock := filepath.Join(flags["--chroot-base-dir"], filepath.Base(flags["--exec-file"]), flags["--id"], "root", socketInJail)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		os.Stderr.WriteString("fake firecracker: " + err.Error() + "\n")
		os.Exit(2)
	}
	console := bufio.NewReader(os.Stdin)
	_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		switch {
		case r.URL.Path == os.Getenv(fakeRejectEnv):
			w.WriteHeader(http.StatusBadRequest)
		case r.Method == http.MethodGet && r.URL.Path == "/version":
			w.WriteHeader(http.StatusOK)
		case strings.Contains(body.String(), "InstanceStart"):
			// Firecracker makes its stdout non-blocking when it builds the VM.
			if err := syscall.SetNonblock(int(os.Stdout.Fd()), true); err != nil {
				os.Exit(3)
			}
			line, _ := console.ReadString('\n')
			os.Stdout.WriteString("console: " + line)
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(body.String(), "SendCtrlAltDel"):
			w.WriteHeader(http.StatusNoContent)
			w.(http.Flusher).Flush()
			os.Exit(0)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
}

func TestDefaultBootArgs(t *testing.T) {
	assert.Equal(t, "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw", DefaultBootArgs("amd64"))
	assert.Equal(t, "keep_bootcon console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw", DefaultBootArgs("arm64"))
}

func TestConfigureOrder(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	cfg := MachineConfig{VCPUs: 2, MemoryMiB: 2048, BootArgs: "x", Tap: "hvm0", MAC: "06:00:AC:10:00:02"}
	require.NoError(t, configure(ctx, fcapi.New(srv.Socket), cfg))
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0", "PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"vcpu_count":2,"mem_size_mib":2048}`, srv.At(0).Body)
	assert.JSONEq(t, `{"kernel_image_path":"/vmlinux","boot_args":"x"}`, srv.At(1).Body)
	assert.JSONEq(t, `{"drive_id":"rootfs","path_on_host":"/rootfs.ext4","is_root_device":true,"is_read_only":false}`, srv.At(2).Body)
	assert.JSONEq(t, `{"iface_id":"eth0","guest_mac":"06:00:AC:10:00:02","host_dev_name":"hvm0"}`, srv.At(3).Body)
	assert.JSONEq(t, `{"action_type":"InstanceStart"}`, srv.At(4).Body)
}

func TestConfigureStopsAtFirstError(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 400)
	err := configure(ctx, fcapi.New(srv.Socket), MachineConfig{VCPUs: 1, MemoryMiB: 128})
	var apiErr *fcapi.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, []string{"PUT /machine-config"}, srv.Lines())
}

// newTestMachine starts cmd and wraps it in a Machine whose API is a recorder
// answering 204 and whose jail lives under t.TempDir().
func newTestMachine(t *testing.T, cmd *exec.Cmd) (*Machine, *fcapitest.Server) {
	t.Helper()
	srv := fcapitest.NewRecorder(t, 204)
	j := (JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: t.TempDir()}).jail()
	require.NoError(t, os.MkdirAll(j.Dir, 0o755))
	require.NoError(t, cmd.Start())
	m := newMachine(cmd, fcapi.New(srv.Socket), j, nil)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-m.exited
	})
	return m, srv
}

func TestStopKillsAfterGrace(t *testing.T) {
	m, srv := newTestMachine(t, exec.Command("sleep", "30"))
	start := time.Now()
	require.NoError(t, m.Stop(ctx, 100*time.Millisecond))
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.NoDirExists(t, m.jail.Dir)
	assert.Equal(t, []string{"PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"action_type":"SendCtrlAltDel"}`, srv.Last().Body)
	require.NoError(t, m.Stop(ctx, 100*time.Millisecond)) // second call is a no-op
	assert.Len(t, srv.Lines(), 1, "second Stop must not touch the VM")

	var exitErr *exec.ExitError
	require.ErrorAs(t, m.Wait(), &exitErr, "a killed process reports its signal")
}

func TestStopAfterExitOnlyRemovesJail(t *testing.T) {
	m, srv := newTestMachine(t, exec.Command("true"))
	require.NoError(t, m.Wait())
	require.NoError(t, m.Stop(ctx, time.Minute))
	assert.Empty(t, srv.Lines(), "no Ctrl-Alt-Del to an exited VM")
	assert.NoDirExists(t, m.jail.Dir)
}

func TestWaitReturnsExitError(t *testing.T) {
	m, _ := newTestMachine(t, exec.Command("sh", "-c", "exit 3"))
	var exitErr *exec.ExitError
	require.ErrorAs(t, m.Wait(), &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())
	require.ErrorAs(t, m.Wait(), &exitErr, "Wait can be called again")
}

func TestWaitAndStopConcurrently(t *testing.T) {
	m, _ := newTestMachine(t, exec.Command("sleep", "30"))
	waited := make(chan error, 2)
	for range 2 {
		go func() { waited <- m.Wait() }()
	}
	require.NoError(t, m.Stop(ctx, 10*time.Millisecond))
	for range 2 {
		select {
		case err := <-waited:
			assert.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Wait did not return after Stop")
		}
	}
}

// fakeMachineConfig returns a config whose jailer is this test binary acting
// as Firecracker, with the jail under a fresh temp dir.
func fakeMachineConfig(t *testing.T) MachineConfig {
	t.Helper()
	t.Setenv(fakeJailerEnv, "1")
	self, err := os.Executable()
	require.NoError(t, err)
	kernel, rootfs := writeSources(t)
	return MachineConfig{
		Jail: JailConfig{ID: "demo", JailerBin: self, FirecrackerBin: "/x/firecracker", ChrootBase: t.TempDir(),
			UID: os.Getuid(), GID: os.Getgid(), KernelPath: kernel, RootfsPath: rootfs},
		VCPUs: 1, MemoryMiB: 128, BootArgs: DefaultBootArgs("amd64"), Tap: "hvm0", MAC: "06:00:AC:10:00:02",
	}
}

func TestStartBootsAndStopShutsDown(t *testing.T) {
	cfg := fakeMachineConfig(t)
	var out bytes.Buffer
	m, err := Start(ctx, cfg, strings.NewReader("hello\n"), &out)
	require.NoError(t, err)
	assert.DirExists(t, m.jail.Dir)

	start := time.Now()
	require.NoError(t, m.Stop(ctx, time.Minute))
	assert.Less(t, time.Since(start), 30*time.Second, "Ctrl-Alt-Del should end the VM well before the grace period")
	require.NoError(t, m.Wait(), "clean guest shutdown")
	assert.NoDirExists(t, m.jail.Dir)
	assert.Equal(t, "console: hello\n", out.String(), "console is the VMM's stdin, output its stdout")
}

func TestStartKeepsCallerFileBlocking(t *testing.T) {
	cfg := fakeMachineConfig(t)
	out, err := os.CreateTemp(t.TempDir(), "out")
	require.NoError(t, err)
	defer out.Close()

	m, err := Start(ctx, cfg, strings.NewReader("hello\n"), out)
	require.NoError(t, err)
	require.NoError(t, m.Stop(ctx, time.Minute))
	require.NoError(t, m.Wait())

	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, out.Fd(), syscall.F_GETFL, 0)
	require.Zero(t, errno)
	assert.Zero(t, flags&syscall.O_NONBLOCK, "a terminal's stdout shares its flags with stdin; the VMM must not change them")
	got, err := os.ReadFile(out.Name())
	require.NoError(t, err)
	assert.Equal(t, "console: hello\n", string(got))
}

// terminal is a console like a user's terminal: it yields its lines, then
// blocks in Read until the test ends. If onBlock is set, the first blocked
// Read calls it once released, as a Ctrl-] handler would.
type terminal struct {
	lines   *strings.Reader
	release chan struct{}
	onBlock func()
	done    chan struct{}
}

func newTerminal(t *testing.T, lines string) *terminal {
	term := &terminal{lines: strings.NewReader(lines), release: make(chan struct{}), done: make(chan struct{})}
	t.Cleanup(func() { close(term.done) })
	return term
}

func (term *terminal) Read(p []byte) (int, error) {
	if term.lines.Len() > 0 {
		return term.lines.Read(p)
	}
	select {
	case <-term.release:
		if term.onBlock != nil {
			term.onBlock()
			term.onBlock = nil
		}
		<-term.done
	case <-term.done:
	}
	return 0, io.EOF
}

// within fails the test unless f returns within d.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
	}
}

func TestWaitAndStopReturnWhileConsoleBlocks(t *testing.T) {
	cfg := fakeMachineConfig(t)
	var out bytes.Buffer
	m, err := Start(ctx, cfg, newTerminal(t, "hello\n"), &out)
	require.NoError(t, err)
	within(t, 10*time.Second, "Stop", func() { assert.NoError(t, m.Stop(ctx, time.Minute)) })
	within(t, 10*time.Second, "Wait", func() { assert.NoError(t, m.Wait(), "a clean exit is not an error") })
	assert.Equal(t, "console: hello\n", out.String())
}

func TestStopFromInsideConsoleRead(t *testing.T) {
	cfg := fakeMachineConfig(t)
	term := newTerminal(t, "hello\n")
	m, err := Start(ctx, cfg, term, &bytes.Buffer{})
	require.NoError(t, err)
	stopped := make(chan error, 1)
	term.onBlock = func() { stopped <- m.Stop(ctx, 10*time.Second) }
	close(term.release) // the user presses Ctrl-]
	within(t, 10*time.Second, "Wait", func() { assert.NoError(t, m.Wait()) })
	within(t, 10*time.Second, "Stop", func() { assert.NoError(t, <-stopped) })
	assert.NoDirExists(t, m.jail.Dir)
}

func TestStartFailsWithBlockedConsole(t *testing.T) {
	cfg := fakeMachineConfig(t)
	t.Setenv(fakeRejectEnv, "/boot-source")
	within(t, 10*time.Second, "Start", func() {
		_, err := Start(ctx, cfg, newTerminal(t, ""), &bytes.Buffer{})
		var apiErr *fcapi.APIError
		assert.ErrorAs(t, err, &apiErr)
	})
	assert.NoDirExists(t, cfg.Jail.jail().Dir)
}

func TestStartWithoutConsole(t *testing.T) {
	cfg := fakeMachineConfig(t)
	var out bytes.Buffer
	m, err := Start(ctx, cfg, nil, &out)
	require.NoError(t, err)
	require.NoError(t, m.Stop(ctx, time.Minute))
	require.NoError(t, m.Wait())
	assert.Equal(t, "console: ", out.String(), "a nil console reads as empty")
}

func TestStartFailsWhenVMMExitsEarly(t *testing.T) {
	cfg := fakeMachineConfig(t)
	cfg.Jail.JailerBin = "false"
	start := time.Now()
	_, err := Start(ctx, cfg, newTerminal(t, ""), &bytes.Buffer{}) // a failed exit is still reported while the console blocks
	require.Error(t, err)
	var exitErr *exec.ExitError
	assert.ErrorAs(t, err, &exitErr)
	assert.Less(t, time.Since(start), 4*time.Second, "an early exit should not wait out the API timeout")
	assert.NoDirExists(t, cfg.Jail.jail().Dir)
}

func TestStartFailsWhenJailerMissing(t *testing.T) {
	cfg := fakeMachineConfig(t)
	cfg.Jail.JailerBin = filepath.Join(t.TempDir(), "no-jailer")
	_, err := Start(ctx, cfg, strings.NewReader(""), &bytes.Buffer{})
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.NoDirExists(t, cfg.Jail.jail().Dir)
}

func TestStartKillsVMMWhenConfigureFails(t *testing.T) {
	cfg := fakeMachineConfig(t)
	t.Setenv(fakeRejectEnv, "/boot-source")
	_, err := Start(ctx, cfg, strings.NewReader(""), &bytes.Buffer{})
	var apiErr *fcapi.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Status)
	assert.NoDirExists(t, cfg.Jail.jail().Dir)
}

func TestStartFailsWhenJailCannotBePrepared(t *testing.T) {
	cfg := fakeMachineConfig(t)
	cfg.Jail.KernelPath = filepath.Join(t.TempDir(), "missing-kernel")
	_, err := Start(ctx, cfg, strings.NewReader(""), &bytes.Buffer{})
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.NoDirExists(t, cfg.Jail.jail().Dir)
}
