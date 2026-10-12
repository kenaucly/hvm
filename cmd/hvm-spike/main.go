// Command hvm-spike is the phase 1 spike: it builds a workspace Dockerfile
// into a root disk and boots it as a jailed Firecracker microVM attached to
// the current terminal. Ctrl-] stops the VM.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/kenaucly/hvm/image"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/network"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/vmm"
)

// escapeByte is Ctrl-], the byte that stops the VM instead of reaching it.
const escapeByte = 0x1d

// stopGrace is how long the guest gets to shut down before it is killed.
const stopGrace = 10 * time.Second

// uidBase plus the VM index is the uid and gid the VM's Firecracker runs as.
const uidBase = 10000

func main() {
	if len(os.Args) < 2 || os.Args[1] != "up" {
		fmt.Fprintln(os.Stderr, "usage: hvm-spike up -f <hvm.yaml> --kernel <vmlinux> --firecracker <bin> --jailer <bin> [--workdir /var/lib/hvm-spike] [--index 0]")
		os.Exit(2)
	}
	if err := up(os.Args[2:]); err != nil {
		fmt.Fprintf(os.Stderr, "hvm-spike: %v\n", err)
		os.Exit(1)
	}
}

type upFlags struct {
	specPath, kernel, firecracker, jailer, workdir string
	index                                          int
}

func parseFlags(args []string) (upFlags, error) {
	var f upFlags
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.StringVar(&f.specPath, "f", "", "path to hvm.yaml")
	fs.StringVar(&f.kernel, "kernel", "", "guest kernel (vmlinux)")
	fs.StringVar(&f.firecracker, "firecracker", "", "firecracker binary")
	fs.StringVar(&f.jailer, "jailer", "", "jailer binary")
	fs.StringVar(&f.workdir, "workdir", "/var/lib/hvm-spike", "build and disk directory")
	fs.IntVar(&f.index, "index", 0, "VM index: selects tap, subnet and uid")
	if err := fs.Parse(args); err != nil {
		return f, err
	}
	if fs.NArg() > 0 {
		return f, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	for _, req := range []struct {
		name string
		p    *string
	}{{"f", &f.specPath}, {"kernel", &f.kernel}, {"firecracker", &f.firecracker}, {"jailer", &f.jailer}} {
		if *req.p == "" {
			return f, fmt.Errorf("-%s is required", req.name)
		}
		abs, err := filepath.Abs(*req.p)
		if err != nil {
			return f, err
		}
		*req.p = abs
	}
	return f, nil
}

func up(args []string) (err error) {
	if os.Geteuid() != 0 {
		return errors.New("must run as root")
	}
	f, err := parseFlags(args)
	if err != nil {
		return err
	}
	ws, err := spec.Load(f.specPath)
	if err != nil {
		return err
	}
	plan, err := network.PlanFor(f.index)
	if err != nil {
		return err
	}

	// SIGINT, SIGTERM, SIGHUP and Ctrl-] cancel ctx: before the VM is up that aborts
	// the build or the boot, after it stops the VM (see below).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	go func() {
		select {
		case <-sigs:
			cancel()
		case <-ctx.Done():
		}
	}()

	r := run.Exec{} // stdout is noise (sysctl, iptables -L); failures carry stderr
	dir := filepath.Join(f.workdir, ws.Name)
	rootDir := filepath.Join(dir, "root")
	tarPath := filepath.Join(dir, "rootfs.tar")
	diskPath := filepath.Join(dir, "rootfs.ext4")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	t := time.Now()
	fmt.Fprintf(os.Stderr, "hvm-spike: building %s\n", ws.Build.Dockerfile)
	b := image.DockerBuildx{Run: r, WorkDir: dir}
	if err := b.Build(ctx, image.BuildRequest{
		ContextDir: ws.Build.Context,
		Dockerfile: ws.Build.Dockerfile,
		Tag:        "hvm-build/" + ws.Name,
		OutputTar:  tarPath,
	}); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "build: %s\n", time.Since(t).Round(time.Millisecond))

	t = time.Now()
	if err := makeDisk(ctx, r, ws, plan, tarPath, rootDir, diskPath); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "disk: %s\n", time.Since(t).Round(time.Millisecond))

	defer func() {
		// A fresh context: teardown must run even when ctx was cancelled.
		err = errors.Join(err, network.Teardown(context.Background(), r, plan))
	}()
	uid := uidBase + f.index
	if err := network.Setup(ctx, r, plan, uid); err != nil {
		return err
	}
	if err := network.EnsureNAT(ctx, r); err != nil {
		return err
	}
	if err := network.AllowForwardThroughDocker(ctx, r); err != nil {
		return err
	}

	restore := func() {}
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		old, err := term.MakeRaw(fd)
		if err != nil {
			return fmt.Errorf("raw terminal: %w", err)
		}
		var once sync.Once
		restore = func() { once.Do(func() { _ = term.Restore(fd, old) }) }
	}
	defer restore()

	var (
		m        *vmm.Machine
		stopOnce sync.Once
		stopErr  error
	)
	// stop is idempotent and serialised: the ctx watcher and the deferred
	// cleanup both call it, and only once m is set.
	stop := func() error {
		stopOnce.Do(func() { stopErr = m.Stop(context.Background(), stopGrace) })
		return stopErr
	}
	// Ctrl-] may arrive while Start is still configuring the VM, so it cancels
	// ctx rather than calling stop directly.
	con := &console{r: os.Stdin, onEscape: cancel}

	fmt.Fprintf(os.Stderr, "hvm-spike: booting %s, Ctrl-] stops it\r\n", ws.Name)
	t = time.Now()
	m, err = vmm.Start(ctx, vmm.MachineConfig{
		Jail: vmm.JailConfig{
			ID:             ws.Name,
			JailerBin:      f.jailer,
			FirecrackerBin: f.firecracker,
			ChrootBase:     vmm.DefaultChrootBase,
			UID:            uid,
			GID:            uid,
			KernelPath:     f.kernel,
			RootfsPath:     diskPath,
		},
		VCPUs:     ws.Resources.VCPUs,
		MemoryMiB: ws.Resources.MemoryMiB,
		BootArgs:  vmm.DefaultBootArgs(runtime.GOARCH),
		Tap:       plan.Tap,
		MAC:       plan.MAC,
	}, con, os.Stdout)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stop()) }()
	go func() {
		<-ctx.Done() // Ctrl-] or a signal; also fires harmlessly when up returns
		_ = stop()
	}()

	waitErr := m.Wait()
	restore()
	fmt.Fprintf(os.Stderr, "\nboot-to-exit: %s\n", time.Since(t).Round(time.Millisecond))
	if waitErr != nil {
		return fmt.Errorf("firecracker: %w", waitErr)
	}
	return nil
}

// makeDisk turns the build tarball into the VM's ext4 root disk and removes
// the intermediate tarball and tree. Leftovers of an interrupted run are
// replaced; the old disk is unlinked rather than overwritten because a
// Firecracker that outlived its spike may still have it open.
func makeDisk(ctx context.Context, r run.Runner, ws *spec.Workspace, plan network.Plan, tarPath, rootDir, diskPath string) error {
	if err := os.RemoveAll(rootDir); err != nil {
		return err
	}
	if err := os.Mkdir(rootDir, 0o755); err != nil {
		return err
	}
	if err := storage.ExtractTar(ctx, r, tarPath, rootDir); err != nil {
		return err
	}
	if err := storage.Finalize(rootDir, storage.GuestIdentity{
		Hostname: ws.Name,
		Addr:     plan.GuestAddr,
		Gateway:  plan.Gateway,
		DNS:      ws.Network.DNS,
	}); err != nil {
		return err
	}
	if err := os.Remove(diskPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := storage.MakeExt4(ctx, r, rootDir, diskPath, int64(ws.Resources.DiskGiB)<<30); err != nil {
		return err
	}
	return errors.Join(os.RemoveAll(rootDir), os.Remove(tarPath))
}

// console passes terminal input to the VM. On Ctrl-] it calls onEscape once
// and ends the input stream; the bytes before it on the same read still pass.
type console struct {
	r        io.Reader
	onEscape func()
	once     sync.Once
}

func (c *console) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if i := bytes.IndexByte(p[:n], escapeByte); i >= 0 {
		c.once.Do(c.onEscape)
		return i, io.EOF
	}
	return n, err
}
