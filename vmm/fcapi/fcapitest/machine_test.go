package fcapitest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

var (
	create = fcapi.SnapshotCreate{SnapshotType: "Full", SnapshotPath: "/snapshot/vmstate", MemFilePath: "/snapshot/memory"}
	load   = fcapi.SnapshotLoad{
		SnapshotPath: "/snapshot/vmstate",
		MemBackend:   fcapi.MemBackend{BackendType: "File", BackendPath: "/snapshot/memory"},
	}
)

// requireStatus asserts err is an *fcapi.APIError with the given status.
func requireStatus(t *testing.T, err error, status int) {
	t.Helper()
	var apiErr *fcapi.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, status, apiErr.Status)
	assert.NotEmpty(t, apiErr.FaultMessage)
}

func TestMachineFollowsFirecrackerStates(t *testing.T) {
	m := fcapitest.NewMachine(t)
	c := fcapi.New(m.Socket)
	require.NoError(t, c.WaitReady(ctx))
	assert.Equal(t, "Not started", m.State())
	assert.False(t, m.Configured())

	requireStatus(t, c.CreateSnapshot(ctx, create), 400)
	requireStatus(t, c.PatchVMState(ctx, fcapi.StatePaused), 400)
	requireStatus(t, c.PatchVMState(ctx, fcapi.StateResumed), 400)

	require.NoError(t, c.Start(ctx))
	assert.Equal(t, "Running", m.State())
	requireStatus(t, c.Start(ctx), 400)
	requireStatus(t, c.CreateSnapshot(ctx, create), 400)
	requireStatus(t, c.PatchVMState(ctx, fcapi.StateResumed), 400)

	require.NoError(t, c.PatchVMState(ctx, fcapi.StatePaused))
	assert.Equal(t, "Paused", m.State())
	requireStatus(t, c.PatchVMState(ctx, fcapi.StatePaused), 400)
	require.NoError(t, c.CreateSnapshot(ctx, create))
	assert.Equal(t, "Paused", m.State())

	require.NoError(t, c.PatchVMState(ctx, fcapi.StateResumed))
	assert.Equal(t, "Running", m.State())
	require.NoError(t, c.SendCtrlAltDel(ctx))
	info, err := c.GetInstanceInfo(ctx)
	require.NoError(t, err)
	assert.Equal(t, fcapi.InstanceInfo{ID: "x", State: "Running", VMMVersion: "1.17.0"}, info)
}

func TestMachineLoadsOnlyBeforeConfiguration(t *testing.T) {
	m := fcapitest.NewMachine(t)
	c := fcapi.New(m.Socket)
	require.NoError(t, c.PutMachineConfig(ctx, fcapi.MachineConfig{VCPUCount: 1, MemSizeMiB: 256}))
	assert.True(t, m.Configured())
	requireStatus(t, c.LoadSnapshot(ctx, load), 400)
	assert.Equal(t, "Not started", m.State())

	for _, configure := range []func(*fcapi.Client) error{
		func(c *fcapi.Client) error {
			return c.PutBootSource(ctx, fcapi.BootSource{KernelImagePath: "/vmlinux"})
		},
		func(c *fcapi.Client) error { return c.PutDrive(ctx, fcapi.Drive{DriveID: "rootfs"}) },
		func(c *fcapi.Client) error {
			return c.PutNetworkInterface(ctx, fcapi.NetworkInterface{IfaceID: "eth0"})
		},
		func(c *fcapi.Client) error { return c.PutVsock(ctx, fcapi.Vsock{GuestCID: 3}) },
	} {
		m := fcapitest.NewMachine(t)
		c := fcapi.New(m.Socket)
		require.NoError(t, configure(c))
		assert.True(t, m.Configured())
		requireStatus(t, c.LoadSnapshot(ctx, load), 400)
	}

	m = fcapitest.NewMachine(t)
	c = fcapi.New(m.Socket)
	resume := load
	resume.ResumeVM = true
	require.NoError(t, c.LoadSnapshot(ctx, resume))
	assert.Equal(t, "Running", m.State())
	assert.False(t, m.Configured())
	requireStatus(t, c.LoadSnapshot(ctx, resume), 400)
	requireStatus(t, c.Start(ctx), 400)

	m = fcapitest.NewMachine(t)
	c = fcapi.New(m.Socket)
	require.NoError(t, c.LoadSnapshot(ctx, load))
	assert.Equal(t, "Paused", m.State())
	require.NoError(t, c.PatchVMState(ctx, fcapi.StateResumed))
	assert.Equal(t, "Running", m.State())
}

func TestMachineRefuse(t *testing.T) {
	m := fcapitest.NewMachine(t)
	c := fcapi.New(m.Socket)
	m.Refuse("PUT /snapshot/create", 500, `{"fault_message":"disk full"}`)
	require.NoError(t, c.Start(ctx))
	require.NoError(t, c.PatchVMState(ctx, fcapi.StatePaused))
	err := c.CreateSnapshot(ctx, create)
	require.EqualError(t, err, "PUT /snapshot/create: firecracker API: status 500: disk full")
	require.EqualError(t, c.CreateSnapshot(ctx, create), "PUT /snapshot/create: firecracker API: status 500: disk full")
	assert.Equal(t, "Paused", m.State())
	assert.Equal(t, []string{"PUT /actions", "PATCH /vm", "PUT /snapshot/create", "PUT /snapshot/create"}, m.Lines())
	m.Refuse("PUT /snapshot/create", 0, "")
	assert.NoError(t, c.CreateSnapshot(ctx, create), "status 0 removes the refusal")
}

func TestMachineRefuseLeavesStateAlone(t *testing.T) {
	m := fcapitest.NewMachine(t)
	c := fcapi.New(m.Socket)
	m.Refuse("PUT /actions", 400, `{"fault_message":"no kernel"}`)
	require.EqualError(t, c.Start(ctx), "PUT /actions: firecracker API: status 400: no kernel")
	assert.Equal(t, "Not started", m.State())
}

func TestHookRunsOnceAnsweredBeforeTheReply(t *testing.T) {
	m := fcapitest.NewMachine(t)
	c := fcapi.New(m.Socket)
	resume := load
	resume.ResumeVM = true
	var seen string
	m.Hook("PUT /snapshot/load", func() { seen = m.State() })
	require.NoError(t, c.LoadSnapshot(ctx, resume))
	assert.Equal(t, "Running", seen, "the state changed before the hook")

	m.Hook("PUT /snapshot/load", nil)
	seen = ""
	requireStatus(t, c.LoadSnapshot(ctx, resume), 400)
	assert.Empty(t, seen, "a removed hook is not called")
}

func TestHookHoldsARefusalBack(t *testing.T) {
	m := fcapitest.NewMachine(t)
	c := fcapi.New(m.Socket)
	release := make(chan struct{})
	m.Refuse("PUT /snapshot/load", 400, `{"fault_message":"bad snapshot"}`)
	m.Hook("PUT /snapshot/load", func() { <-release })
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	err := c.LoadSnapshot(short, load)
	close(release)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var apiErr *fcapi.APIError
	assert.False(t, errors.As(err, &apiErr), "no answer reached the client")
	assert.Equal(t, "Not started", m.State())
}
