package vmm

import (
	"context"
	"net/netip"
	"testing"

	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func TestBootArgs(t *testing.T) {
	addr, gw := netip.MustParsePrefix("172.16.0.2/30"), netip.MustParseAddr("172.16.0.1")
	assert.Equal(t, "console=ttyS0 reboot=k panic=1 selinux=0 ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off", BootArgs("amd64", addr, gw))
	assert.Equal(t, "keep_bootcon console=ttyS0 reboot=k panic=1 selinux=0 ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off", BootArgs("arm64", addr, gw))
	assert.Contains(t, BootArgs("amd64", netip.MustParsePrefix("10.0.0.5/24"), netip.MustParseAddr("10.0.0.1")), "ip=10.0.0.5::10.0.0.1:255.255.255.0::eth0:off")
}

func TestConfigureOrder(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	cfg := MachineConfig{VCPUs: 2, MemoryMiB: 2048, BootArgs: "x", Tap: "hvm0", MAC: "06:00:AC:10:00:02", VsockPath: VsockInJail}
	require.NoError(t, Configure(ctx, fcapi.New(srv.Socket), cfg))
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0", "PUT /vsock", "PUT /balloon", "PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"vcpu_count":2,"mem_size_mib":2048}`, srv.At(0).Body)
	assert.JSONEq(t, `{"kernel_image_path":"/vmlinux","boot_args":"x"}`, srv.At(1).Body)
	assert.JSONEq(t, `{"drive_id":"rootfs","path_on_host":"/rootfs.ext4","is_root_device":true,"is_read_only":false}`, srv.At(2).Body)
	assert.JSONEq(t, `{"iface_id":"eth0","guest_mac":"06:00:AC:10:00:02","host_dev_name":"hvm0"}`, srv.At(3).Body)
	assert.JSONEq(t, `{"guest_cid":3,"uds_path":"/run/vsock.socket"}`, srv.At(4).Body)
	assert.JSONEq(t, `{"amount_mib":0,"deflate_on_oom":true,"stats_polling_interval_s":1,"free_page_reporting":true}`, srv.At(5).Body)
	assert.JSONEq(t, `{"action_type":"InstanceStart"}`, srv.At(6).Body)
	assert.NotContains(t, srv.Lines(), "PUT /drives/data", "no data drive without DataDisk")
}

func TestConfigureAttachesDataDisk(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	cfg := MachineConfig{VCPUs: 2, MemoryMiB: 2048, BootArgs: "x", Tap: "hvm0", MAC: "06:00:AC:10:00:02", VsockPath: VsockInJail, DataDisk: true}
	require.NoError(t, Configure(ctx, fcapi.New(srv.Socket), cfg))
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /drives/data", "PUT /network-interfaces/eth0", "PUT /vsock", "PUT /balloon", "PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"drive_id":"data","path_on_host":"/data.ext4","is_root_device":false,"is_read_only":false}`, srv.At(3).Body)
}

func TestConfigureWithoutVsock(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 204)
	cfg := MachineConfig{VCPUs: 1, MemoryMiB: 128, BootArgs: "x", Tap: "hvm0", MAC: "06:00:AC:10:00:02"}
	require.NoError(t, Configure(ctx, fcapi.New(srv.Socket), cfg))
	assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0", "PUT /balloon", "PUT /actions"}, srv.Lines())
	assert.JSONEq(t, `{"action_type":"InstanceStart"}`, srv.At(5).Body)
}

func TestConfigureStopsAtFirstError(t *testing.T) {
	srv := fcapitest.NewRecorder(t, 400)
	err := Configure(ctx, fcapi.New(srv.Socket), MachineConfig{VCPUs: 1, MemoryMiB: 128})
	var apiErr *fcapi.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, []string{"PUT /machine-config"}, srv.Lines())
}
