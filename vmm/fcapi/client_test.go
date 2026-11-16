package fcapi

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func TestPutDrive(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	c := New(srv.Socket)
	require.NoError(t, c.PutDrive(ctx, Drive{DriveID: "rootfs", PathOnHost: "/rootfs.ext4", IsRootDevice: true}))
	assert.Equal(t, "PUT /drives/rootfs", srv.Last().Line())
	assert.JSONEq(t, `{"drive_id":"rootfs","path_on_host":"/rootfs.ext4","is_root_device":true,"is_read_only":false}`, srv.Last().Body)
}

func TestPutMachineConfigBootSourceAndNetworkInterface(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	c := New(srv.Socket)
	require.NoError(t, c.PutMachineConfig(ctx, MachineConfig{VCPUCount: 2, MemSizeMiB: 1024}))
	require.NoError(t, c.PutBootSource(ctx, BootSource{KernelImagePath: "/vmlinux", BootArgs: "console=ttyS0"}))
	require.NoError(t, c.PutNetworkInterface(ctx, NetworkInterface{IfaceID: "eth0", GuestMAC: "06:00:AC:10:00:02", HostDevName: "hvm0"}))
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /network-interfaces/eth0"}, srv.Lines())
	assert.JSONEq(t, `{"vcpu_count":2,"mem_size_mib":1024}`, srv.At(0).Body)
	assert.JSONEq(t, `{"kernel_image_path":"/vmlinux","boot_args":"console=ttyS0"}`, srv.At(1).Body)
	assert.JSONEq(t, `{"iface_id":"eth0","guest_mac":"06:00:AC:10:00:02","host_dev_name":"hvm0"}`, srv.At(2).Body)
}

func TestPutVsock(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	require.NoError(t, New(srv.Socket).PutVsock(ctx, Vsock{GuestCID: 3, UDSPath: "/run/vsock.socket"}))
	assert.Equal(t, []string{"PUT /vsock"}, srv.Lines())
	assert.JSONEq(t, `{"guest_cid":3,"uds_path":"/run/vsock.socket"}`, srv.At(0).Body)
}

func TestStartAndCtrlAltDel(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	c := New(srv.Socket)
	require.NoError(t, c.Start(ctx))
	require.NoError(t, c.SendCtrlAltDel(ctx))
	assert.Equal(t, []string{"PUT /actions", "PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"action_type":"InstanceStart"}`, srv.At(0).Body)
	assert.JSONEq(t, `{"action_type":"SendCtrlAltDel"}`, srv.At(1).Body)
}

func TestAPIErrorCarriesFaultMessage(t *testing.T) {
	srv := fcapitest.NewRecorderBody(t, 400, `{"fault_message":"Invalid kernel path"}`)
	err := New(srv.Socket).PutBootSource(ctx, BootSource{KernelImagePath: "/nope"})
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Status)
	assert.Equal(t, "Invalid kernel path", apiErr.FaultMessage)
}

func TestAPIErrorKeepsNonJSONBody(t *testing.T) {
	srv := fcapitest.NewRecorderBody(t, 500, "  internal failure\n")
	err := New(srv.Socket).Start(ctx)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 500, apiErr.Status)
	assert.Equal(t, "internal failure", apiErr.FaultMessage)
}

func TestWaitReady(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 200)
	require.NoError(t, New(srv.Socket).WaitReady(ctx))
	assert.Equal(t, []string{"GET /version"}, srv.Lines())
}

func TestWaitReadyTimesOutWithoutSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	require.Error(t, New(filepath.Join(t.TempDir(), "missing.sock")).WaitReady(ctx))
}

func TestGetInstanceInfo(t *testing.T) {
	srv := fcapitest.NewRecorderBody(t, 200, `{"id":"demo","state":"Running","vmm_version":"1.17.0","app_name":"Firecracker"}`)
	info, err := New(srv.Socket).GetInstanceInfo(ctx)
	require.NoError(t, err)
	assert.Equal(t, InstanceInfo{ID: "demo", State: "Running", VMMVersion: "1.17.0"}, info)
	assert.Equal(t, "GET /", srv.Last().Line())
}

func TestResponseOverLimitIsRefused(t *testing.T) {
	srv := fcapitest.NewRecorderBody(t, 200, strings.Repeat("x", 1<<20+1))
	c := New(srv.Socket)
	_, err := c.GetInstanceInfo(ctx)
	require.ErrorIs(t, err, ErrResponseTooLarge)
	err = c.PutMachineConfig(ctx, MachineConfig{VCPUCount: 1, MemSizeMiB: 256})
	require.ErrorIs(t, err, ErrResponseTooLarge)
}

func TestResponseAtLimitIsRead(t *testing.T) {
	srv := fcapitest.NewRecorderBody(t, 400, strings.Repeat("x", 1<<20))
	c := New(srv.Socket)
	var apiErr *APIError
	require.ErrorAs(t, c.PutMachineConfig(ctx, MachineConfig{VCPUCount: 1, MemSizeMiB: 256}), &apiErr)
	assert.Equal(t, 400, apiErr.Status)
	assert.Len(t, apiErr.FaultMessage, 1<<20)
}

func TestGetInstanceInfoError(t *testing.T) {
	srv := fcapitest.NewRecorderBody(t, 500, `{"fault_message":"nope"}`)
	_, err := New(srv.Socket).GetInstanceInfo(ctx)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 500, apiErr.Status)
	assert.Equal(t, "nope", apiErr.FaultMessage)
}

func TestPatchVMState(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	require.NoError(t, New(srv.Socket).PatchVMState(ctx, StatePaused))
	assert.Equal(t, []string{"PATCH /vm"}, srv.Lines())
	assert.JSONEq(t, `{"state":"Paused"}`, srv.At(0).Body)

	srv = fcapitest.NewRecorderBody(t, 400, `{"fault_message":"not running"}`)
	err := New(srv.Socket).PatchVMState(ctx, StateResumed)
	require.EqualError(t, err, "PATCH /vm: firecracker API: status 400: not running")
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Status)
	assert.JSONEq(t, `{"state":"Resumed"}`, srv.At(0).Body)
}

func TestCreateSnapshotBody(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	require.NoError(t, New(srv.Socket).CreateSnapshot(ctx, SnapshotCreate{
		SnapshotType: "Full", SnapshotPath: "/snapshot/vmstate", MemFilePath: "/snapshot/memory",
	}))
	assert.Equal(t, []string{"PUT /snapshot/create"}, srv.Lines())
	assert.JSONEq(t, `{"snapshot_type":"Full","snapshot_path":"/snapshot/vmstate","mem_file_path":"/snapshot/memory"}`, srv.At(0).Body)
}

func TestLoadSnapshotBody(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	c := New(srv.Socket)
	load := SnapshotLoad{
		SnapshotPath: "/snapshot/vmstate",
		MemBackend:   MemBackend{BackendType: "File", BackendPath: "/snapshot/memory"},
		ResumeVM:     true,
	}
	load.ClockRealtime = true
	require.NoError(t, c.LoadSnapshot(ctx, load))
	load.ClockRealtime = false
	require.NoError(t, c.LoadSnapshot(ctx, load))
	assert.Equal(t, []string{"PUT /snapshot/load", "PUT /snapshot/load"}, srv.Lines())
	assert.JSONEq(t, `{"snapshot_path":"/snapshot/vmstate","mem_backend":{"backend_type":"File","backend_path":"/snapshot/memory"},"resume_vm":true,"clock_realtime":true}`, srv.At(0).Body)
	assert.JSONEq(t, `{"snapshot_path":"/snapshot/vmstate","mem_backend":{"backend_type":"File","backend_path":"/snapshot/memory"},"resume_vm":true}`, srv.At(1).Body)
}

func TestBalloonCalls(t *testing.T) {
	srv := fcapitest.NewMachine(t)
	c := New(srv.Socket)
	require.NoError(t, c.PutBalloon(ctx, Balloon{DeflateOnOOM: true, StatsPollingIntervalS: 1, FreePageReporting: true}))
	assert.Equal(t, "PUT /balloon", srv.Last().Line())
	assert.JSONEq(t, `{"amount_mib":0,"deflate_on_oom":true,"stats_polling_interval_s":1,"free_page_reporting":true}`, srv.Last().Body)
	assert.True(t, srv.Configured())
	require.NoError(t, c.Start(ctx))
	srv.SetGuestMemory(3939, 980, 3627, 2809)
	require.NoError(t, c.PatchBalloon(ctx, 3115))
	assert.Equal(t, "PATCH /balloon", srv.Last().Line())
	assert.JSONEq(t, `{"amount_mib":3115}`, srv.Last().Body)
	st, err := c.GetBalloonStats(ctx)
	require.NoError(t, err)
	assert.Equal(t, BalloonStats{TargetMiB: 3115, ActualMiB: 3115, FreeMemory: 980 << 20,
		TotalMemory: 3939 << 20, AvailableMemory: 3627 << 20, DiskCaches: 2809 << 20}, st)
	assert.Equal(t, []int{980, 3939, 3627, 2809}, []int{st.FreeMiB(), st.TotalMiB(), st.AvailableMiB(), st.CachesMiB()})
	mib, installed := srv.BalloonTarget()
	assert.Equal(t, 3115, mib)
	assert.True(t, installed)
}

func TestBalloonCallsWithoutDevice(t *testing.T) {
	srv := fcapitest.NewMachine(t)
	c := New(srv.Socket)
	require.NoError(t, c.Start(ctx))
	var apiErr *APIError
	require.ErrorAs(t, c.PatchBalloon(ctx, 1), &apiErr)
	assert.Equal(t, 400, apiErr.Status)
	_, err := c.GetBalloonStats(ctx)
	require.ErrorAs(t, err, &apiErr)
	require.ErrorAs(t, c.PutBalloon(ctx, Balloon{}), &apiErr, "no balloon after the start")
}

func TestMachineBalloonStalls(t *testing.T) {
	srv := fcapitest.NewMachine(t)
	c := New(srv.Socket)
	require.NoError(t, c.PutBalloon(ctx, Balloon{}))
	require.NoError(t, c.Start(ctx))
	srv.StallBalloon(1000)
	require.NoError(t, c.PatchBalloon(ctx, 3115))
	st, err := c.GetBalloonStats(ctx)
	require.NoError(t, err)
	assert.Equal(t, []int{3115, 1000}, []int{st.TargetMiB, st.ActualMiB})
}
