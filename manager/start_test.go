package manager_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest/guesttest"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartHappyPath(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	got, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	assert.Empty(t, got.LastError)
	dir := filepath.Join(f.data, "vms", w.ID)
	jail := filepath.Join(f.chroot, "firecracker", w.ID, "root")
	assert.FileExists(t, filepath.Join(jail, "rootfs.ext4"))
	assert.FileExists(t, filepath.Join(jail, "firecracker.log"))
	calls := f.r.calls()
	i := len(calls) - 1
	for ; i >= 0 && !strings.HasPrefix(calls[i], "systemd-run"); i-- {
	}
	require.GreaterOrEqual(t, i, 0, "systemd-run was called")
	assert.Equal(t, "systemd-run --unit=hvm-vm-"+w.ID+" --quiet --property=StandardInput=null --property=StandardOutput=append:"+filepath.Join(dir, "console.log")+
		" --property=StandardError=inherit --property=UMask=0077 --property=Description=HVM workspace demo ("+w.ID+") "+
		"/opt/hvm/bin/jailer --id "+w.ID+" --exec-file /opt/hvm/bin/firecracker --uid 10000 --gid 10000 --chroot-base-dir "+f.chroot+
		" --cgroup-version 2 -- --api-sock /run/firecracker.socket --log-path /firecracker.log --level Warning", calls[i])
	assert.Equal(t, "systemctl reset-failed hvm-vm-"+w.ID+".service", calls[i-1], "a leftover failed unit is unloaded before launch")
	assert.Contains(t, calls[:i], "ip tuntap add dev hvm0 mode tap user 10000")
	assert.Contains(t, calls[:i], "ip link set dev hvm0 address 06:01:AC:10:00:01", "the tap's MAC survives a resume")
	assert.Contains(t, calls[:i], "nft add table ip hvm")
	assert.Contains(t, calls[:i], "nft list chain ip hvm output")
	assert.Contains(t, calls[:i], `nft add element ip hvm owners { "hvm0" . 1000 }`)
	assert.Contains(t, calls[:i], "iptables -n -L DOCKER-USER")
	lines := f.rec.Lines()
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0",
		"PUT /vsock", "PUT /balloon", "PUT /actions"}, lines[len(lines)-7:])
	assert.Contains(t, f.rec.At(len(lines)-1).Body, "InstanceStart")
	assert.JSONEq(t, `{"amount_mib":0,"deflate_on_oom":true,"stats_polling_interval_s":1,"free_page_reporting":true}`, f.rec.At(len(lines)-2).Body)
	assert.JSONEq(t, `{"guest_cid":3,"uds_path":"/run/vsock.socket"}`, f.rec.At(len(lines)-3).Body)
	assert.Contains(t, f.rec.At(len(lines)-4).Body, `"guest_mac":"06:00:AC:10:00:02"`)
	assert.Contains(t, f.rec.At(len(lines)-4).Body, `"host_dev_name":"hvm0"`)
	assert.Contains(t, f.rec.At(len(lines)-6).Body, `"boot_args":"console=ttyS0 reboot=k panic=1 selinux=0 ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off"`)
	assert.GreaterOrEqual(t, f.agent.Connections(), 1, "the agent was probed")
}

// TestStartRecordsBalloon checks a boot records the balloon device on the
// row and a created workspace that never booted has none.
func TestStartRecordsBalloon(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	assert.False(t, storeRow(t, f, w.ID).Balloon)
	w = f.running(t, 1000, "demo2")
	assert.True(t, storeRow(t, f, w.ID).Balloon)
}

// TestResumeLeavesBalloonColumn checks a resume keeps the column as the
// boot that took the snapshot left it.
func TestResumeLeavesBalloonColumn(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	require.NoError(t, f.st.SetBalloon(ctx, w.ID, false)) // as a row suspended before 8a
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.False(t, storeRow(t, f, w.ID).Balloon)
}

// TestResumeResetsBalloon checks a resume patches the balloon of a VM booted
// with one back to 0 after the snapshot load, sends nothing for a VM without
// one, and starts all the same when the patch is refused.
func TestResumeResetsBalloon(t *testing.T) {
	for _, tc := range []struct {
		name    string
		balloon bool
		refuse  bool
		want    []string
	}{
		{"with a balloon", true, false, []string{"PUT /snapshot/load", "PATCH /balloon"}},
		{"without one", false, false, []string{"PUT /snapshot/load"}},
		{"patch refused", true, true, []string{"PUT /snapshot/load", "PATCH /balloon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			w := f.suspended(t, 1000, "demo")
			require.NoError(t, f.st.SetBalloon(ctx, w.ID, tc.balloon))
			if tc.refuse {
				f.rec.Refuse("PATCH /balloon", 400, "")
			}
			n := len(f.rec.Lines())
			f.r.show = []string{showActive}
			got, err := f.m.Start(ctx, 1000, "demo", io.Discard)
			require.NoError(t, err)
			assert.Equal(t, "running", got.State)
			lines := f.rec.Lines()[n:]
			assert.Equal(t, tc.want, nonGET(lines))
			if i := slices.Index(lines, "PATCH /balloon"); i >= 0 {
				assert.JSONEq(t, `{"amount_mib":0}`, f.rec.At(n+i).Body)
			}
		})
	}
}

func TestStartWaitsForLateAgent(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 3*time.Second)
	var probes atomic.Int32
	late := guesttest.Listen(t, func(port uint32, c net.Conn) {
		if probes.Add(1) < 3 { // refuse the first two probes
			c.Close()
			return
		}
		guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, guesttest.HoldOpen)(port, c)
	})
	f.withAgent(t, late)
	f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	got, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	assert.GreaterOrEqual(t, late.Connections(), 3)
}

func TestStartFailsWhenAgentNeverAnswers(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 500*time.Millisecond)
	f.withAgent(t, guesttest.Refusing(t))
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.EqualError(t, err, "agent: guest agent did not answer within 500ms")
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, err.Error(), row.LastError)
	assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
}

func TestStartLogsLastProbeErrorWhenAgentNeverAnswers(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 500*time.Millisecond)
	f.withAgent(t, guesttest.Refusing(t))
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	logs := captureLog(t)
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.EqualError(t, err, "agent: guest agent did not answer within 500ms")
	out := logs.String()
	assert.Contains(t, out, `level=WARN msg="agent: readiness probe failed" workspace=`+w.ID+` err=`)
	assert.Contains(t, out, "vsock connect port 1024: ", "the last probe's own error is logged")
}

func TestStartFailsWhenSSHDNeverAnswers(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 500*time.Millisecond)
	// Setup is answered, then nothing.
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
		if fr, err := wire.NewDecoder(c).Read(); err == nil && fr.Type == wire.TypeSetup {
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeDone})
		}
		io.Copy(io.Discard, c)
	})))
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	logs := captureLog(t)
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.EqualError(t, err, "agent: sshd did not answer within 500ms")
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, err.Error(), row.LastError)
	assert.Contains(t, logs.String(), `level=WARN msg="agent: sshd probe failed" workspace=`+w.ID)
}

func TestStartWaitsForLateSSHD(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 3*time.Second)
	var connects atomic.Int32
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
		fr, err := wire.NewDecoder(c).Read()
		if err == nil && fr.Type == wire.TypeSetup {
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeDone})
			return
		}
		if err != nil || fr.Type != wire.TypeConnect {
			return
		}
		if connects.Add(1) < 3 { // sshd not up yet: refused twice
			wire.NewEncoder(c).WriteJSON(wire.TypeError, wire.Error{Message: "connect 127.0.0.1:22: connection refused"})
			return
		}
		wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeConnected})
		io.Copy(io.Discard, c)
	})))
	f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	got, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	assert.GreaterOrEqual(t, connects.Load(), int32(3))
}

func TestStartFailsAtOnceOnProtocolMismatch(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 5*time.Second)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 7}, nil)))
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	start := time.Now()
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.EqualError(t, err, "agent: protocol 7 not supported; run hvm rebuild")
	assert.Less(t, time.Since(start), 2*time.Second)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, 7, row.AgentProtocol, "the refused start records the protocol the agent announced")
}

func TestStartAttachesAndMountsDataDisk(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	lines := f.rec.Lines()
	assert.Contains(t, lines, "PUT /drives/data")
	assert.Less(t, lastIndex(lines, "PUT /drives/rootfs"), lastIndex(lines, "PUT /drives/data"))
	assert.Equal(t, []wire.Mount{{Label: "hvm-data", Path: "/home"}}, f.agent.Mounts())
	jail := filepath.Join(f.chroot, "firecracker", w.ID, "root")
	assert.FileExists(t, filepath.Join(jail, "data.ext4"))
	assert.Equal(t, "running", storeRow(t, f, w.ID).State)
}

func TestStartWithoutDataDiskSendsEmptySetup(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	setups := f.agent.Setups()
	require.Len(t, setups, 1, "a setup is sent at every start, mounts or not")
	assert.Empty(t, setups[0].Mounts)
	assert.Empty(t, setups[0].Secrets)
	assert.Empty(t, setups[0].User)
	assert.NotContains(t, f.rec.Lines(), "PUT /drives/data")
	assert.NoFileExists(t, filepath.Join(f.chroot, "firecracker", w.ID, "root", "data.ext4"))
}

func TestStartFailsWhenSetupFails(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.FailingSetup(t, wire.Hello{Protocol: wire.Protocol}, "mount /home: no such device"))
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	start := time.Now()
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	assert.EqualError(t, err, "agent: setup failed: mount /home: no such device")
	assert.Less(t, time.Since(start), 2*time.Second, "a refused setup is not retried")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State)
	assert.Equal(t, "agent: setup failed: mount /home: no such device", row.LastError)
}

func TestStartSetupHangIsNamed(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 300*time.Millisecond)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, nil))) // hello, then nothing
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	logs := captureLog(t)
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	assert.EqualError(t, err, "agent: setup did not answer within 300ms")
	assert.Equal(t, store.StateStopped, storeRow(t, f, w.ID).State)
	assert.Contains(t, logs.String(), `level=WARN msg="agent: setup request failed" workspace=`+w.ID)
}

func TestStartDeliversSecrets(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	f.r.output("docker image inspect", imageConfig("dev\n"))
	f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}})
	f.r.show = []string{showActive}
	got, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, []wire.Setup{{
		Secrets:  []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}},
		User:     "dev",
		Identity: IdentityOf(storeRow(t, f, got.ID)),
	}}, f.agent.Setups())
}

func TestStartSendsIdentity(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	row := storeRow(t, f, w.ID)
	setups := f.agent.Setups()
	require.NotEmpty(t, setups)
	assert.Equal(t, IdentityOf(row), setups[len(setups)-1].Identity)
	assert.Equal(t, wire.Identity{Hostname: "demo", DNS: row.DNS}, setups[len(setups)-1].Identity)
}

func TestStartRetriesSetupUntilDone(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 3*time.Second)
	var setups atomic.Int32
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
		fr, err := wire.NewDecoder(c).Read()
		if err != nil {
			return
		}
		switch fr.Type {
		case wire.TypeSetup:
			if setups.Add(1) < 3 { // the first two replies are lost
				return
			}
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeDone})
		case wire.TypeConnect:
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeConnected})
		}
		io.Copy(io.Discard, c)
	})))
	f.createWithData(t, 1000, "demo", "/home", 20)
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, int32(3), setups.Load())
}

func TestStartFailsWhenVMDiesWaitingForAgent(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 5*time.Second)
	f.withAgent(t, guesttest.Refusing(t))
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive, showActive, showActive, showFailed1} // active through launch and the API wait, then dead
	start := time.Now()
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorContains(t, err, "agent: unit exited: exit-code, exit status 1")
	assert.Less(t, time.Since(start), 3*time.Second)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
}

func TestStartSilentAgentAfterConnectIsBounded(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 500*time.Millisecond)
	// The vsock answers OK but the peer never sends Hello: the Hello deadline
	// follows the stage's, so a silent peer cannot hold it for 5 s per probe.
	f.withAgent(t, guesttest.Listen(t, func(_ uint32, c net.Conn) { _, _ = io.Copy(io.Discard, c) }))
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	start := time.Now()
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.EqualError(t, err, "agent: guest agent did not answer within 500ms")
	assert.Less(t, time.Since(start), 2*time.Second)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
}

func TestStartRefusesNonStopped(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateRunning, ""))
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	assert.ErrorIs(t, err, ErrState)
	assert.ErrorContains(t, err, "running")
}

func TestStartRefusesWorkspaceWithoutHostKey(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, os.Remove(filepath.Join(f.data, "vms", w.ID, "ssh_host_ed25519_key.pub")))
	before := len(f.r.calls())
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: workspace has no host key; run hvm rebuild")
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Empty(t, row.LastError)
	assert.Empty(t, f.r.calls()[before:], "nothing is booted")
	assert.Empty(t, f.rec.Lines(), "Firecracker is never configured")
}

func TestStartFailsAtNetwork(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	f.r.fail("ip tuntap add", errors.New("RTNETLINK answers: Operation not permitted"))
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorContains(t, err, "network: ")
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Contains(t, row.LastError, "Operation not permitted")
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	calls := f.r.calls()
	assert.NotContains(t, strings.Join(calls, "\n"), "systemd-run")
	assert.Contains(t, calls, "ip link del hvm0")
}

// splitChrootBase returns a fresh chroot base under /var/tmp, removed when
// the test ends, and skips the test unless it is on another filesystem than
// the fixture's data directory, as on a host whose /tmp is a tmpfs.
func splitChrootBase(t *testing.T, f *fixture) string {
	t.Helper()
	base, err := os.MkdirTemp("/var/tmp", "hvm-jail-test-")
	if err != nil {
		t.Skipf("no /var/tmp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	var baseStat, dataStat syscall.Stat_t
	require.NoError(t, syscall.Stat(base, &baseStat))
	require.NoError(t, syscall.Stat(f.data, &dataStat))
	if baseStat.Dev == dataStat.Dev {
		t.Skip("/var/tmp and the test's temp dir are on one filesystem")
	}
	return base
}

// jailFilesystemError is what Start returns on a chroot base on another
// filesystem than the data directory.
const jailFilesystemError = "prepare jail: rootfs.ext4: jail and disks on different filesystems; put --jailer-dir on the filesystem of --data-dir"

func TestStartRefusesJailOnAnotherFilesystem(t *testing.T) {
	f := newFixture(t)
	base := splitChrootBase(t, f)
	f.chroot = base
	f.m = New(f.cfgWith(func(c *Config) { c.ChrootBase = base }), f.st)
	w := f.create(t, 1000, "demo")
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorIs(t, err, vmm.ErrJailFilesystem)
	assert.EqualError(t, err, jailFilesystemError)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, jailFilesystemError, row.LastError)
	assert.NoDirExists(t, filepath.Join(base, "firecracker", w.ID))
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "systemd-run")
}

func TestStartResumeRefusesJailOnAnotherFilesystem(t *testing.T) {
	f := newFixture(t)
	base := splitChrootBase(t, f)
	w := f.suspended(t, 1000, "demo") // under the fixture's own base
	n := len(f.r.calls())
	f.chroot = base
	f.m = New(f.cfgWith(func(c *Config) { c.ChrootBase = base }), f.st)
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorIs(t, err, vmm.ErrJailFilesystem)
	assert.EqualError(t, err, jailFilesystemError)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateSuspended, row.State, "the guest never ran")
	assert.Equal(t, jailFilesystemError, row.LastError)
	assert.Equal(t, f.cfg.FirecrackerVersion, row.SnapshotFirecracker)
	assert.Equal(t, KernelRelease(), row.SnapshotKernel)
	state, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "systemd-run")
	assert.NoDirExists(t, filepath.Join(base, "firecracker", w.ID))
}

func TestStartFailsWhenUnitDiesBeforeReady(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) {
		c.APISocket = func(*vmm.Jail) string { return filepath.Join(t.TempDir(), "none.sock") }
	}), f.st)
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showFailed1}
	start := time.Now()
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorContains(t, err, "wait for api: unit exited: exit-code, exit status 1")
	assert.Less(t, time.Since(start), 3*time.Second, "fails fast, not at the 5 s timeout")
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, err.Error(), row.LastError)
	assert.Contains(t, f.r.calls(), "systemctl reset-failed hvm-vm-"+w.ID+".service")
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
}

func TestStartFailsWhenConfigureRejected(t *testing.T) {
	rec := fcapitest.NewRecorderFunc(t, func(w http.ResponseWriter, r *http.Request) { // GET /version must answer 200 for WaitReady
		if r.Method == http.MethodPut {
			w.WriteHeader(400)
			io.WriteString(w, `{"fault_message":"bad vcpu"}`)
		}
	})
	f := newFixtureWithRecorder(t, rec)
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorContains(t, err, "configure: ")
	require.ErrorContains(t, err, "bad vcpu")
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	calls := f.r.calls()
	kill := slices.Index(calls, "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	reset := lastIndex(calls, "systemctl reset-failed hvm-vm-"+w.ID+".service")
	require.GreaterOrEqual(t, kill, 0, "the unit is killed")
	require.Greater(t, reset, kill, "cleanup's reset-failed comes after the kill")
	assert.True(t, slices.ContainsFunc(calls[kill:reset], func(c string) bool { return strings.HasPrefix(c, "systemctl show") }),
		"the killed unit is polled before cleanup")
	assert.Contains(t, calls[kill:], "ip link del hvm0")
}

// lastIndex returns the index of the last element of s equal to v, or -1.
func lastIndex(s []string, v string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == v {
			return i
		}
	}
	return -1
}

func TestStartWhileStartingIsBusy(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.rec = fcapitest.NewRecorderFunc(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/actions" {
			time.Sleep(300 * time.Millisecond)
		}
	})
	f.m = New(f.cfgWith(func(c *Config) { c.APISocket = func(*vmm.Jail) string { return f.rec.Socket } }), f.st)
	done := make(chan error, 1)
	go func() { _, err := f.m.Start(ctx, 1000, "demo", io.Discard); done <- err }()
	time.Sleep(100 * time.Millisecond)
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	assert.ErrorIs(t, err, ErrBusy)
	_, err = f.m.Stop(ctx, 1000, "demo", time.Second)
	assert.ErrorIs(t, err, ErrBusy)
	require.NoError(t, <-done)
	assert.Equal(t, 1, strings.Count(strings.Join(f.r.calls(), "\n"), "systemd-run"))
}

func TestStartCompletesAfterClientCancel(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rec := fcapitest.NewRecorderFunc(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/actions" {
			cancel() // the client goes away mid-boot
			time.Sleep(200 * time.Millisecond)
		}
	})
	f := newFixtureWithRecorder(t, rec)
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	got, err := f.m.Start(cctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	assert.Empty(t, got.LastError)
	require.Error(t, cctx.Err(), "the request context was cancelled during the boot")
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "systemctl kill")
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	assert.Equal(t, "PUT /actions", rec.Last().Line())
}

func TestStartRotatesConsoleLog(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	dir := filepath.Join(f.data, "vms", w.ID)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "console.log"), []byte("boot one\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "console.log.1"), []byte("boot zero\n"), 0o600))
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	prev, err := os.ReadFile(filepath.Join(dir, "console.log.1"))
	require.NoError(t, err)
	assert.Equal(t, "boot one\n", string(prev), "the previous boot's log is kept once")
	assert.NoFileExists(t, filepath.Join(dir, "console.log"), "the new boot starts a fresh log")
	var buf strings.Builder
	require.NoError(t, f.m.Logs(ctx, 1000, "demo", false, &buf))
	assert.Empty(t, buf.String(), "logs shows the latest boot only")
}

func TestStartFailsWhenConfigureHangs(t *testing.T) {
	ShortenConfigureTimeout(t, 100*time.Millisecond)
	release := make(chan struct{})
	rec := fcapitest.NewRecorderFunc(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/machine-config" {
			<-release // the VMM accepts the request and never answers
		}
	})
	t.Cleanup(func() { close(release) }) // runs before the recorder's own Close
	f := newFixtureWithRecorder(t, rec)
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	done := make(chan error, 1)
	go func() { _, err := f.m.Start(ctx, 1000, "demo", io.Discard); done <- err }()
	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return: the configure stage has no deadline")
	}
	require.ErrorContains(t, err, "configure: ")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Contains(t, row.LastError, "configure: ")
	calls := strings.Join(f.r.calls(), "\n")
	assert.Contains(t, calls, "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	assert.Contains(t, calls, "ip link del hvm0")
	_, err = f.m.Stop(ctx, 1000, "demo", time.Second)
	require.NoError(t, err, "the workspace lock was released")
}

// stuck creates owner's workspace name, starts it and stops it with a unit
// that outlives SIGKILL, returning the row recorded "still active after kill".
func (f *fixture) stuck(t *testing.T, owner int, name string) api.Workspace {
	t.Helper()
	ShortenStopTimings(t, 100*time.Millisecond)
	w := f.running(t, owner, name)
	f.r.show = []string{showActive}
	f.r.afterKill = showActive
	_, err := f.m.Stop(ctx, owner, name, 50*time.Millisecond)
	require.ErrorIs(t, err, ErrStuck)
	f.r.afterKill = ""
	return w
}

func TestStartRefusesStuckUnit(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showActive} // the old VM is still alive
	before := len(f.r.calls())
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorIs(t, err, ErrStuck)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "still active after kill", row.LastError)
	after := strings.Join(f.r.calls()[before:], "\n")
	assert.NotContains(t, after, "systemd-run")
	assert.NotContains(t, after, "ip link del")
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID), "the jail stays under the live VM")
}

func TestStartRefusesStuckUnitWithUnreadableStatus(t *testing.T) {
	f := newFixture(t)
	f.stuck(t, 1000, "demo")
	f.r.fail("systemctl show", errors.New("Failed to connect to bus"))
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorIs(t, err, ErrStuck)
	assert.ErrorContains(t, err, "Failed to connect to bus")
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "systemd-run hvm")
}

func TestStartReleasesStuckUnitOnceGone(t *testing.T) {
	f := newFixture(t)
	f.stuck(t, 1000, "demo")
	f.r.show = []string{showKilled, showActive} // the old VM has died; the new one is active
	before := len(f.r.calls())
	got, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	assert.Empty(t, got.LastError)
	calls := f.r.calls()[before:]
	require.True(t, strings.HasPrefix(calls[0], "systemctl show"), "the old unit is checked before anything is touched: %q", calls[0])
	del := slices.Index(calls, "ip link del hvm0")
	run := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "systemd-run") })
	require.GreaterOrEqual(t, del, 0, "the old tap is released")
	require.Greater(t, run, del, "before the new VM is launched")
}

func TestStartStuckBeforeHostKey(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	require.NoError(t, os.Remove(filepath.Join(f.data, "vms", w.ID, "ssh_host_ed25519_key.pub")))
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorIs(t, err, ErrStuck)
	assert.NotErrorIs(t, err, ErrState)
	assert.True(t, strings.HasPrefix(err.Error(), "start: "), err)
}

func TestStartMissingDataDisk(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 10)
	require.NoError(t, os.Remove(filepath.Join(f.data, "vms", w.ID, "data.ext4")))
	n := len(f.r.calls())
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorIs(t, err, ErrState)
	assert.Equal(t, "wrong workspace state: data disk is missing; run hvm rebuild", err.Error())
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "systemd-run")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Empty(t, row.LastError)
}

// lockedBuffer is a bytes.Buffer safe for concurrent use.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog sends the default slog logger's output, at every level, to the
// returned buffer for the rest of the test.
func captureLog(t *testing.T) *lockedBuffer {
	var b lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &b
}

// nonGET returns the lines of lines that are not GET requests, the calls
// that change a Firecracker rather than ask it.
func nonGET(lines []string) []string {
	return slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return strings.HasPrefix(l, "GET ") })
}

// clocksource writes a host clocksource file holding content and points a
// resume at it until t ends.
func clocksource(t *testing.T, content string) {
	path := filepath.Join(t.TempDir(), "current_clocksource")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	SetClocksourcePath(t, path)
}

func TestStartResumesSuspended(t *testing.T) {
	clocksource(t, "tsc\n")
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	n := len(f.rec.Lines())
	setups := len(f.agent.Setups())
	f.r.show = []string{showActive}

	got, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	assert.Empty(t, got.LastError)

	lines := f.rec.Lines()[n:]
	assert.Equal(t, []string{"PUT /snapshot/load", "PATCH /balloon"}, nonGET(lines), "no configuration call before or after the load, only the balloon reset")
	load := slices.Index(lines, "PUT /snapshot/load")
	require.GreaterOrEqual(t, load, 0)
	want := `{"snapshot_path":"/snapshot/vmstate","mem_backend":{"backend_type":"File","backend_path":"/snapshot/memory"},"resume_vm":true}`
	if runtime.GOARCH == "amd64" {
		want = `{"snapshot_path":"/snapshot/vmstate","mem_backend":{"backend_type":"File","backend_path":"/snapshot/memory"},"resume_vm":true,"clock_realtime":true}`
	}
	assert.JSONEq(t, want, f.rec.At(n+load).Body)

	jailSnap := filepath.Join(f.jailDir(w), "root", "snapshot")
	assert.FileExists(t, filepath.Join(jailSnap, "vmstate"))
	assert.FileExists(t, filepath.Join(jailSnap, "memory"))
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)), "the load spends the snapshot")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.SnapshotFirecracker)
	assert.Empty(t, row.SnapshotKernel)

	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw, wire.TypeSetup, wire.TypeConnect}, tail(f.agent.Requests(), 4))
	assert.Len(t, f.agent.Setups(), setups+1, "a setup is sent at every start")
	thaws := f.agent.Thaws()
	require.NotEmpty(t, thaws)
	assert.InDelta(t, time.Now().UnixNano(), thaws[len(thaws)-1].Now, float64(time.Minute), "the thaw carries the host's time")
}

func TestStartResumeOmitsClockRealtimeWithoutTSC(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setPath func(t *testing.T)
	}{
		{"kvm-clock", func(t *testing.T) { clocksource(t, "kvm-clock\n") }},
		{"missing file", func(t *testing.T) { SetClocksourcePath(t, filepath.Join(t.TempDir(), "absent")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setPath(t)
			f := newFixture(t)
			f.suspended(t, 1000, "demo")
			n := len(f.rec.Lines())
			f.r.show = []string{showActive}

			_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
			require.NoError(t, err)
			load := slices.Index(f.rec.Lines()[n:], "PUT /snapshot/load")
			require.GreaterOrEqual(t, load, 0)
			assert.JSONEq(t, `{"snapshot_path":"/snapshot/vmstate","mem_backend":{"backend_type":"File","backend_path":"/snapshot/memory"},"resume_vm":true}`,
				f.rec.At(n+load).Body)
		})
	}
}

func TestStartResumeDeliversSecretsStoredWhileSuspended(t *testing.T) {
	f := newFixture(t)
	f.suspended(t, 1000, "demo")
	_, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, io.Discard)
	require.NoError(t, err)
	f.r.show = []string{showActive}

	_, err = f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	setups := f.agent.Setups()
	require.NotEmpty(t, setups)
	assert.Equal(t, []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, setups[len(setups)-1].Secrets)
}

// refusedResume asserts that a Start of the suspended workspace w, owned by
// 1000 and called demo, fails with ErrState as msg and touches nothing.
func refusedResume(t *testing.T, f *fixture, w api.Workspace, msg string) {
	t.Helper()
	n := len(f.r.calls())
	lines := len(f.rec.Lines())
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, msg)
	assert.Empty(t, f.r.calls()[n:], "nothing is touched")
	assert.Len(t, f.rec.Lines(), lines, "Firecracker is never reached")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateSuspended, row.State)
	assert.Empty(t, row.LastError)
}

func TestStartRefusesSnapshotFromAnotherFirecracker(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	require.NoError(t, f.st.SetSnapshot(ctx, w.ID, "Firecracker v1.16.0", KernelRelease()))
	refusedResume(t, f, w, "wrong workspace state: snapshot was taken with firecracker v1.16.0 on kernel "+
		KernelRelease()+"; run hvm stop, then hvm start")
	state, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
}

func TestStartRefusesSnapshotFromAnotherKernel(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	require.NoError(t, f.st.SetSnapshot(ctx, w.ID, f.cfg.FirecrackerVersion, "0.0.0"))
	refusedResume(t, f, w, "wrong workspace state: snapshot was taken with firecracker v1.17.0 on kernel 0.0.0; run hvm stop, then hvm start")
}

func TestStartRefusesMissingSnapshotFiles(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	_, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	require.NoError(t, os.Remove(memory))
	refusedResume(t, f, w, "wrong workspace state: snapshot is missing; run hvm stop, then hvm start")
}

func TestStartResumeLoadErrorStaysSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	f.r.afterKill = showKilled
	f.rec.Refuse("PUT /snapshot/load", 400, `{"fault_message":"bad snapshot"}`)
	f.r.show = []string{showActive}

	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "restore: "), err.Error())
	assert.Contains(t, err.Error(), "bad snapshot")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateSuspended, row.State, "the guest never ran")
	assert.Equal(t, err.Error(), row.LastError)
	assert.Equal(t, f.cfg.FirecrackerVersion, row.SnapshotFirecracker)
	assert.Equal(t, KernelRelease(), row.SnapshotKernel)
	state, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
	assert.Equal(t, 2, strings.Count(strings.Join(f.r.calls(), "\n"), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service"),
		"the suspend's kill and the restore's")
	assert.NoDirExists(t, f.jailDir(w))
}

func TestStartResumeThawErrorStops(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	f.r.afterKill = showKilled
	f.withAgent(t, guesttest.FailingThaw(t, testHello, "thaw /home: invalid argument"))
	f.r.show = []string{showActive}

	start := time.Now()
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	assert.EqualError(t, err, "agent: thaw failed: thaw /home: invalid argument")
	assert.Less(t, time.Since(start), 2*time.Second, "a refused thaw is not retried")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State, "the guest ran: a failed boot")
	assert.Equal(t, err.Error(), row.LastError)
	assert.Empty(t, row.SnapshotFirecracker)
	assert.Empty(t, row.SnapshotKernel)
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)))
	assert.NoDirExists(t, f.jailDir(w))
}

func TestStartResumeSSHDTimeoutStops(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	f.r.afterKill = showKilled
	ShortenAgentTimeout(t, 500*time.Millisecond)
	// Thaw and Setup are answered; sshd refuses every connect.
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(testHello, func(c net.Conn) {
		fr, err := wire.NewDecoder(c).Read()
		if err != nil {
			return
		}
		switch fr.Type {
		case wire.TypeThaw, wire.TypeSetup:
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeDone})
		case wire.TypeConnect:
			wire.NewEncoder(c).WriteJSON(wire.TypeError, wire.Error{Message: "connect 127.0.0.1:22: connection refused"})
			return
		}
		io.Copy(io.Discard, c)
	})))
	f.r.show = []string{showActive}

	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.EqualError(t, err, "agent: sshd did not answer within 500ms")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State)
	assert.Equal(t, err.Error(), row.LastError)
	assert.Empty(t, row.SnapshotFirecracker)
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)))
}

func TestStartResumeThawTimeoutNamesStage(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	f.r.afterKill = showKilled
	ShortenAgentTimeout(t, 500*time.Millisecond)
	// The probe's Hello is answered; a Thaw is read and never answered.
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(testHello, func(c net.Conn) {
		if _, err := wire.NewDecoder(c).Read(); err != nil {
			return
		}
		io.Copy(io.Discard, c)
	})))
	f.r.show = []string{showActive}
	logs := captureLog(t)

	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.EqualError(t, err, "agent: thaw did not answer within 500ms")
	assert.Contains(t, logs.String(), `level=WARN msg="agent: thaw request failed" workspace=`+w.ID)
	assert.Equal(t, store.StateStopped, storeRow(t, f, w.ID).State)
}

func TestStartResumeRetriedThawCarriesFreshTime(t *testing.T) {
	f := newFixture(t)
	f.suspended(t, 1000, "demo")
	// The first two Thaws are read and dropped, the connection closed
	// without an answer; the third and everything after are answered.
	var mu sync.Mutex
	var thaws []wire.Thaw
	var sent []time.Time
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(testHello, func(c net.Conn) {
		fr, err := wire.NewDecoder(c).Read()
		if err != nil {
			return
		}
		switch fr.Type {
		case wire.TypeThaw:
			var req wire.Thaw
			if fr.Unmarshal(&req) != nil {
				return
			}
			mu.Lock()
			thaws = append(thaws, req)
			sent = append(sent, time.Now())
			drop := len(thaws) <= 2
			mu.Unlock()
			if drop {
				return
			}
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeDone})
		case wire.TypeSetup:
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeDone})
		case wire.TypeConnect:
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeConnected})
		}
		io.Copy(io.Discard, c)
	})))
	f.r.show = []string{showActive}

	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, thaws, 3)
	assert.Greater(t, thaws[2].Now, thaws[0].Now, "a retried thaw carries the time it is sent, not the first attempt's")
	for i, req := range thaws {
		assert.InDelta(t, sent[i].UnixNano(), req.Now, float64(100*time.Millisecond), "thaw %d carries the host's time when it was sent", i)
	}
}

func TestStartBootSendsNoThaw(t *testing.T) {
	f := newFixture(t)
	f.running(t, 1000, "demo")
	assert.NotContains(t, f.agent.Requests(), wire.TypeThaw)
	assert.NotEmpty(t, f.agent.Requests())
}

// resumeOnMachine points f's Firecracker API at a fresh machine, as the
// new unit of a resume brings, keeping f's store, runner and agent.
func (f *fixture) resumeOnMachine(t *testing.T) {
	t.Helper()
	f.rec = fcapitest.NewMachine(t)
	rec := f.rec
	f.m = New(f.cfgWith(func(c *Config) { c.APISocket = func(*vmm.Jail) string { return rec.Socket } }), f.st)
}

func TestStartResumeLoadTimeoutSpendsSnapshot(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	f.r.afterKill = showKilled
	f.resumeOnMachine(t)
	ShortenConfigureTimeout(t, 200*time.Millisecond)
	// The load runs the guest, but its answer comes too late.
	f.rec.Hook("PUT /snapshot/load", func() { time.Sleep(time.Second) })
	f.r.show = []string{showActive}
	logs := captureLog(t)

	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "restore: "), err.Error())
	assert.Contains(t, logs.String(), "spending the snapshot")
	assert.Contains(t, logs.String(), "instance_state=Running")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State, "the guest may have run: a failed boot")
	assert.Equal(t, err.Error(), row.LastError)
	assert.Empty(t, row.SnapshotFirecracker)
	assert.Empty(t, row.SnapshotKernel)
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)))
	assert.NoDirExists(t, f.jailDir(w))
}

func TestStartResumeFailedSpendStoresOneLine(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	f.r.afterKill = showKilled
	f.resumeOnMachine(t)
	ShortenConfigureTimeout(t, 200*time.Millisecond)
	dir := filepath.Join(f.data, "vms", w.ID)
	// The load runs the guest and answers too late; by then the snapshot
	// sits in the jail and <dir> is a file, so the spend cannot remove
	// <dir>/snapshot.
	f.rec.Hook("PUT /snapshot/load", func() {
		if err := os.Rename(dir, dir+".moved"); err != nil {
			t.Errorf("move %s: %v", dir, err)
		}
		if err := os.WriteFile(dir, nil, 0o600); err != nil {
			t.Errorf("write %s: %v", dir, err)
		}
		time.Sleep(time.Second)
	})
	f.r.show = []string{showActive}

	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "restore: "), err.Error())
	assert.Contains(t, err.Error(), "\nspend snapshot: ", "the returned error keeps both pieces")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State)
	assert.NotContains(t, row.LastError, "\n", "hvm ls shows one line")
	assert.Equal(t, strings.ReplaceAll(err.Error(), "\n", "; "), row.LastError)
}

func TestStartResumeLoadTimeoutNotStartedStaysSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	f.r.afterKill = showKilled
	f.resumeOnMachine(t)
	ShortenConfigureTimeout(t, 200*time.Millisecond)
	// Firecracker never got as far as the load and answers too late.
	f.rec.Refuse("PUT /snapshot/load", 500, `{"fault_message":"late"}`)
	f.rec.Hook("PUT /snapshot/load", func() { time.Sleep(time.Second) })
	f.r.show = []string{showActive}
	logs := captureLog(t)

	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "restore: "), err.Error())
	assert.NotContains(t, err.Error(), "late", "the answer never arrived")
	assert.Contains(t, logs.String(), "keeping the snapshot")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateSuspended, row.State, "the guest never ran")
	assert.Equal(t, err.Error(), row.LastError)
	assert.Equal(t, f.cfg.FirecrackerVersion, row.SnapshotFirecracker)
	state, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
}

func TestStartBootClearsStaleSnapshotColumns(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, f.st.SetSnapshot(ctx, w.ID, f.cfg.FirecrackerVersion, KernelRelease()))
	stray := vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID))
	require.NoError(t, os.Mkdir(stray, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stray, "memory"), []byte("x"), 0o600))
	f.r.show = []string{showActive}

	got, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.SnapshotFirecracker)
	assert.Empty(t, row.SnapshotKernel)
	assert.NoDirExists(t, stray)
	assert.NoDirExists(t, filepath.Join(f.jailDir(w), "root", "snapshot"))
	assert.NotContains(t, f.rec.Lines(), "PUT /snapshot/load")
	assert.Contains(t, f.rec.Lines(), "PUT /actions", "booted")
}

func TestStartResumeNetworkFailureStaysSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	n := len(f.r.calls())
	f.r.fail("ip tuntap add", errors.New("RTNETLINK answers: Operation not permitted"))
	f.r.show = []string{showActive}

	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "network: "), err.Error())
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateSuspended, row.State)
	assert.True(t, strings.HasPrefix(row.LastError, "network: "), row.LastError)
	assert.Equal(t, f.cfg.FirecrackerVersion, row.SnapshotFirecracker)
	assert.Equal(t, KernelRelease(), row.SnapshotKernel)
	state, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
	calls := strings.Join(f.r.calls()[n:], "\n")
	assert.NotContains(t, calls, "systemctl kill")
	assert.NotContains(t, calls, "systemd-run")
	assert.NoDirExists(t, f.jailDir(w))
}

func TestStartRefusesSuspendedWithoutHostKey(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	require.NoError(t, os.Remove(filepath.Join(f.data, "vms", w.ID, "ssh_host_ed25519_key.pub")))
	refusedResume(t, f, w, "wrong workspace state: workspace has no host key; run hvm rebuild")
	state, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
}

func TestStartRefusesSuspendedWithoutDataDisk(t *testing.T) {
	f := newFixture(t)
	f.createWithData(t, 1000, "demo", "/home", 10)
	f.r.show = []string{showActive}
	w, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	w = f.suspend(t, w)
	require.NoError(t, os.Remove(filepath.Join(f.data, "vms", w.ID, "data.ext4")))
	refusedResume(t, f, w, "wrong workspace state: data disk is missing; run hvm rebuild")
	state, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
	assert.Equal(t, f.cfg.FirecrackerVersion, storeRow(t, f, w.ID).SnapshotFirecracker)
}

func TestStartSendsEnvironment(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	f.createWithEnv(t, 1000, "demo", envConfig, map[string]string{"PATH": "$HOME/bin:$PATH", "EDITOR": "vim"}, "~/app")
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	setups := f.agent.Setups()
	require.Len(t, setups, 1)
	assert.Equal(t, envImage, setups[0].ImageEnv)
	assert.Equal(t, []string{"EDITOR=vim", "PATH=$HOME/bin:$PATH"}, setups[0].Env)
	assert.Equal(t, "~/app", setups[0].Workdir)
}
