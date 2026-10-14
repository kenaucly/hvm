package vmm

import (
	"context"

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

// DefaultBootArgs returns the kernel command line for a guest on goarch.
// On arm64 the boot console is kept so early output reaches the serial port.
func DefaultBootArgs(goarch string) string {
	const args = "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw"
	if goarch == "arm64" {
		return "keep_bootcon " + args
	}
	return args
}

// Configure sets up the machine, boot source, root drive, when cfg.DataDisk is
// set the data drive, the network interface (eth0) and, when cfg.VsockPath is
// set, the vsock device, then starts the VM. The API must be ready.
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
	return api.Start(ctx)
}
