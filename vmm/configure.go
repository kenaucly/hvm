package vmm

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	"github.com/kenaucly/hvm/vmm/fcapi"
)

// MachineConfig describes the VM Firecracker runs.
type MachineConfig struct {
	VCPUs     int
	MemoryMiB int
	BootArgs  string
	Tap       string // host tap device backing the guest's eth0
	MAC       string // guest MAC of eth0
	VsockPath string // uds_path of the vsock device as Firecracker sees it; empty means no device
	DataDisk  bool   // attach DataInJail as drive "data"
}

// GuestCID is the vsock context ID of every guest; each VM has its own
// device, so the CID need not be unique across VMs.
const GuestCID = 3

// BootArgs returns the kernel command line for a guest on goarch at addr
// behind gw: the serial console, reboot and panic settings, selinux=0, and
// an ip= parameter that has the kernel configure eth0 with addr's address
// and prefix and gw as the default route before init runs. Firecracker
// appends pci=off, root=/dev/vda rw for the root drive and the
// virtio_mmio.device entries itself. addr is an IPv4 prefix, as
// network.PlanFor hands out, since the netmask is rendered with a 32-bit
// mask. On arm64 the boot console is kept so early output reaches the
// serial port.
func BootArgs(goarch string, addr netip.Prefix, gw netip.Addr) string {
	mask := net.IP(net.CIDRMask(addr.Bits(), 32)).String()
	args := "console=ttyS0 reboot=k panic=1 selinux=0 " +
		fmt.Sprintf("ip=%s::%s:%s::eth0:off", addr.Addr(), gw, mask)
	if goarch == "arm64" {
		return "keep_bootcon " + args
	}
	return args
}

// Balloon is the balloon device every VM boots with: inflated to nothing,
// deflating when the guest runs out of memory, its statistics polled every
// second, and free page reporting on so the guest hands freed pages back to
// the host.
var Balloon = fcapi.Balloon{AmountMiB: 0, DeflateOnOOM: true, StatsPollingIntervalS: 1, FreePageReporting: true}

// Configure sets up the machine, boot source, root drive, when cfg.DataDisk is
// set the data drive, the network interface (eth0), when cfg.VsockPath is set
// the vsock device, and always the Balloon device, then starts the VM. The API
// must be ready.
func Configure(ctx context.Context, api *fcapi.Client, cfg MachineConfig) error {
	if err := api.PutMachineConfig(ctx, fcapi.MachineConfig{VCPUCount: cfg.VCPUs, MemSizeMiB: cfg.MemoryMiB}); err != nil {
		return err
	}
	if err := api.PutBootSource(ctx, fcapi.BootSource{KernelImagePath: KernelInJail, BootArgs: cfg.BootArgs}); err != nil {
		return err
	}
	if err := api.PutDrive(ctx, fcapi.Drive{DriveID: "rootfs", PathOnHost: RootfsInJail, IsRootDevice: true, IsReadOnly: false}); err != nil {
		return err
	}
	if cfg.DataDisk {
		if err := api.PutDrive(ctx, fcapi.Drive{DriveID: "data", PathOnHost: DataInJail, IsRootDevice: false, IsReadOnly: false}); err != nil {
			return err
		}
	}
	if err := api.PutNetworkInterface(ctx, fcapi.NetworkInterface{IfaceID: "eth0", GuestMAC: cfg.MAC, HostDevName: cfg.Tap}); err != nil {
		return err
	}
	if cfg.VsockPath != "" {
		if err := api.PutVsock(ctx, fcapi.Vsock{GuestCID: GuestCID, UDSPath: cfg.VsockPath}); err != nil {
			return err
		}
	}
	if err := api.PutBalloon(ctx, Balloon); err != nil {
		return err
	}
	return api.Start(ctx)
}
