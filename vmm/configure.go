package vmm

import (
	"context"

	"github.com/kenaucly/hvm/vmm/fcapi"
)

// MachineConfig describes one microVM: its jail and the VM Firecracker runs.
type MachineConfig struct {
	Jail      JailConfig
	VCPUs     int
	MemoryMiB int
	BootArgs  string
	Tap       string // host tap device backing the guest's eth0
	MAC       string // guest MAC of eth0
}

// DefaultBootArgs returns the kernel command line for a guest on goarch.
// On arm64 the boot console is kept so early output reaches the serial port.
func DefaultBootArgs(goarch string) string {
	const args = "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw"
	if goarch == "arm64" {
		return "keep_bootcon " + args
	}
	return args
}

// Configure sets up the machine, boot source, root drive and network
// interface (eth0), then starts the VM. The API must be ready.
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
	if err := api.PutNetworkInterface(ctx, fcapi.NetworkInterface{IfaceID: "eth0", GuestMAC: cfg.MAC, HostDevName: cfg.Tap}); err != nil {
		return err
	}
	return api.Start(ctx)
}
