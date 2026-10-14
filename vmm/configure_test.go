package vmm

import (
	"context"
	"testing"

	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func TestDefaultBootArgs(t *testing.T) {
	assert.Equal(t, "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw", DefaultBootArgs("amd64"))
	assert.Equal(t, "keep_bootcon console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw", DefaultBootArgs("arm64"))
}

func TestConfigureOrder(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	cfg := MachineConfig{VCPUs: 2, MemoryMiB: 2048, BootArgs: "x", Tap: "hvm0", MAC: "06:00:AC:10:00:02", VsockPath: VsockInJail}
	require.NoError(t, Configure(ctx, fcapi.New(srv.Socket), cfg))
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0", "PUT /vsock", "PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"vcpu_count":2,"mem_size_mib":2048}`, srv.At(0).Body)
	assert.JSONEq(t, `{"kernel_image_path":"/vmlinux","boot_args":"x"}`, srv.At(1).Body)
	assert.JSONEq(t, `{"drive_id":"rootfs","path_on_host":"/rootfs.ext4","is_root_device":true,"is_read_only":false}`, srv.At(2).Body)
	assert.JSONEq(t, `{"iface_id":"eth0","guest_mac":"06:00:AC:10:00:02","host_dev_name":"hvm0"}`, srv.At(3).Body)
	assert.JSONEq(t, `{"guest_cid":3,"uds_path":"/run/vsock.socket"}`, srv.At(4).Body)
	assert.JSONEq(t, `{"action_type":"InstanceStart"}`, srv.At(5).Body)
	assert.NotContains(t, srv.Lines(), "PUT /drives/data", "no data drive without DataDisk")
}

func TestConfigureAttachesDataDisk(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	cfg := MachineConfig{VCPUs: 2, MemoryMiB: 2048, BootArgs: "x", Tap: "hvm0", MAC: "06:00:AC:10:00:02", VsockPath: VsockInJail, DataDisk: true}
	require.NoError(t, Configure(ctx, fcapi.New(srv.Socket), cfg))
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /drives/data", "PUT /network-interfaces/eth0", "PUT /vsock", "PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"drive_id":"data","path_on_host":"/data.ext4","is_root_device":false,"is_read_only":false}`, srv.At(3).Body)
}

func TestConfigureWithoutVsock(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	cfg := MachineConfig{VCPUs: 1, MemoryMiB: 128, BootArgs: "x", Tap: "hvm0", MAC: "06:00:AC:10:00:02"}
	require.NoError(t, Configure(ctx, fcapi.New(srv.Socket), cfg))
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0", "PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"action_type":"InstanceStart"}`, srv.At(4).Body)
}

func TestConfigureStopsAtFirstError(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 400)
	err := Configure(ctx, fcapi.New(srv.Socket), MachineConfig{VCPUs: 1, MemoryMiB: 128})
	var apiErr *fcapi.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, []string{"PUT /machine-config"}, srv.Lines())
}
