// Command hvmd is the HVM workspace daemon: it serves the workspace API on a
// Unix socket and runs each workspace's jailed Firecracker as a transient
// systemd unit. It must run as root.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/daemon"
	"github.com/kenaucly/hvm/internal/hostmem"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
)

// version is hvmd's version, set at link time with -X main.version=.
var version = "dev"

// maxContextLimit is the largest --max-context hvmd accepts, so that
// maxBody cannot overflow.
const maxContextLimit = 1 << 40

// config is hvmd's command line.
type config struct {
	socket       string
	dataDir      string
	kernel       string
	firecracker  string
	jailer       string
	jailerDir    string
	agent        string
	pollInterval time.Duration
	maxContext   int64
	quota        manager.Quota
	defaultDNS   []string
	// reclaimBelowMiB is --reclaim-below-mib: -1 for 15% of the host's
	// memory, 0 for never.
	reclaimBelowMiB int
	showVersion     bool
}

// parseFlags parses hvmd's command line, reporting errors and the usage to
// stderr. It rejects positional arguments, a --jailer-dir that is not an
// absolute path other than /, a poll interval that is not positive, a
// context limit below one byte or above 1 TiB and a negative quota,
// --max-snapshot-gib excepted, whose -1 default stands for the value of
// --max-disk-gib and which only rejects values below -1, a --default-dns
// that is not a comma-separated list of IP addresses and a
// --reclaim-below-mib below -1, its unset default. With --version it
// skips those checks, since hvmd only prints its version and exits.
func parseFlags(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("hvmd", flag.ContinueOnError)
	fs.StringVar(&c.socket, "socket", "/run/hvm/hvmd.sock", "API socket")
	fs.StringVar(&c.dataDir, "data-dir", "/var/lib/hvm", "state directory: hvm.db and vms/<id>")
	fs.StringVar(&c.kernel, "kernel", "/opt/hvm/vmlinux", "guest kernel for new workspaces")
	fs.StringVar(&c.firecracker, "firecracker", "/opt/hvm/bin/firecracker", "Firecracker binary")
	fs.StringVar(&c.jailer, "jailer", "/opt/hvm/bin/jailer", "jailer binary")
	fs.StringVar(&c.jailerDir, "jailer-dir", vmm.DefaultChrootBase, "jailer chroot base, on the same filesystem as --data-dir")
	fs.StringVar(&c.agent, "agent", "/opt/hvm/bin/hvm-agent", "guest agent binary baked into new images")
	fs.DurationVar(&c.pollInterval, "poll-interval", 2*time.Second, "how often running VMs' units are polled")
	fs.Int64Var(&c.maxContext, "max-context", 1<<30, "byte limit on an uploaded build context")
	fs.IntVar(&c.quota.Workspaces, "max-workspaces", 0, "workspaces one user may have (0: unlimited)")
	fs.IntVar(&c.quota.VCPUs, "max-vcpus", 0, "vCPUs one user's workspaces may add up to (0: unlimited)")
	fs.IntVar(&c.quota.MemoryMiB, "max-memory-mib", 0, "MiB of memory one user's workspaces may add up to (0: unlimited)")
	fs.IntVar(&c.quota.DiskGiB, "max-disk-gib", 0, "GiB of disk one user's workspaces may add up to (0: unlimited)")
	fs.IntVar(&c.quota.SnapshotGiB, "max-snapshot-gib", -1, "GiB of snapshots one user may hold, labelled ones at their disk sizes and suspended workspaces at their memory (unset: the value of --max-disk-gib; 0: unlimited)")
	fs.IntVar(&c.quota.Sessions, "max-sessions", 32, "exec and connect sessions one user may have open (0: unlimited)")
	var dns string
	fs.StringVar(&dns, "default-dns", strings.Join(spec.DefaultDNS, ","), "resolvers of a workspace whose hvm.yaml names none, comma-separated")
	fs.IntVar(&c.reclaimBelowMiB, "reclaim-below-mib", -1, "squeeze guests' file cache while the host's available memory is below this many MiB (unset: 15% of the host's memory; 0: never)")
	fs.BoolVar(&c.showVersion, "version", false, "print hvmd's version and exit")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if c.showVersion {
		return c, nil
	}
	var err error
	var dnsErr error
	c.defaultDNS, dnsErr = parseDNS(dns)
	switch {
	case fs.NArg() > 0:
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case !filepath.IsAbs(c.jailerDir) || filepath.Clean(c.jailerDir) == "/":
		err = errors.New("--jailer-dir must be an absolute path other than /")
	case c.pollInterval <= 0:
		err = fmt.Errorf("--poll-interval must be positive, got %v", c.pollInterval)
	case c.maxContext < 1:
		err = fmt.Errorf("--max-context must be at least 1, got %d", c.maxContext)
	case c.maxContext > maxContextLimit:
		err = fmt.Errorf("--max-context must be at most %d (1 TiB), got %d", int64(maxContextLimit), c.maxContext)
	case c.quota.Workspaces < 0 || c.quota.VCPUs < 0 || c.quota.MemoryMiB < 0 || c.quota.DiskGiB < 0 || c.quota.Sessions < 0:
		err = errors.New("--max-workspaces, --max-vcpus, --max-memory-mib, --max-disk-gib and --max-sessions must not be negative")
	case dnsErr != nil:
		err = dnsErr
	case c.reclaimBelowMiB < -1:
		err = errors.New("--reclaim-below-mib must be at least -1")
	case c.quota.SnapshotGiB < -1:
		err = errors.New("--max-snapshot-gib must be at least -1")
	case c.quota.SnapshotGiB == -1:
		c.quota.SnapshotGiB = c.quota.DiskGiB
	}
	if err != nil {
		fmt.Fprintln(fs.Output(), err)
		fs.Usage()
		return config{}, err
	}
	return c, nil
}

// parseDNS splits s, --default-dns, on commas, trims the spaces around
// each item and checks that each is an IP address.
func parseDNS(s string) ([]string, error) {
	items := strings.Split(s, ",")
	for i, item := range items {
		items[i] = strings.TrimSpace(item)
		if _, err := netip.ParseAddr(items[i]); err != nil {
			return nil, fmt.Errorf("--default-dns: must be a comma-separated list of IP addresses, got %q", s)
		}
	}
	return items, nil
}

// reclaimThreshold is the host's available memory, in MiB, below which hvmd
// squeezes guests: 15% of hostTotalMiB when flag, --reclaim-below-mib, is
// -1, and flag otherwise.
func reclaimThreshold(flag, hostTotalMiB int) int {
	if flag == -1 {
		return hostTotalMiB * 15 / 100
	}
	return flag
}

func main() {
	c, err := parseFlags(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	if err != nil {
		os.Exit(2)
	}
	if c.showVersion {
		fmt.Printf("hvmd %s\n", version)
		os.Exit(0)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = serve(ctx, c)
	cancel()
	if err != nil {
		slog.Error("hvmd failed", "err", err)
		os.Exit(1)
	}
}

// serve runs hvmd with c until ctx is done.
func serve(ctx context.Context, c config) error {
	if os.Geteuid() != 0 {
		return errors.New("must run as root")
	}
	info, err := os.Stat(c.agent)
	if err != nil {
		return fmt.Errorf("agent binary: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("agent binary: %s is not a regular file", c.agent)
	}
	if err := os.MkdirAll(c.dataDir, 0o755); err != nil {
		return err
	}
	// Before anything touches the store or the host: a second hvmd's
	// reconcile would kill the first one's starting workspaces.
	lock, err := lockDataDir(c.dataDir)
	if err != nil {
		return err
	}
	defer lock.Close() // keeps the lock held until serve returns
	if err := os.MkdirAll(filepath.Join(c.dataDir, "vms"), 0o700); err != nil {
		return err
	}
	out, err := run.Exec{}.Output(ctx, c.firecracker, "--version")
	if err != nil {
		return fmt.Errorf("firecracker version: %w", err)
	}
	fcVersion, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	fcVersion = strings.TrimSpace(fcVersion)
	hostTotalMiB := 0
	if c.reclaimBelowMiB == -1 {
		if hostTotalMiB, _, err = hostmem.Meminfo(hostmem.MeminfoPath); err != nil {
			return fmt.Errorf("read host memory: %w", err)
		}
	}
	reclaimBelow := reclaimThreshold(c.reclaimBelowMiB, hostTotalMiB)

	st, err := store.Open(filepath.Join(c.dataDir, "hvm.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	m := manager.New(manager.Config{
		DataDir:            c.dataDir,
		Kernel:             c.kernel,
		Firecracker:        c.firecracker,
		Jailer:             c.jailer,
		ChrootBase:         c.jailerDir,
		FirecrackerVersion: fcVersion,
		MaxContext:         c.maxContext,
		PollInterval:       c.pollInterval,
		Quota:              c.quota,
		Agent:              c.agent,
		DefaultDNS:         c.defaultDNS,
		NewRunner:          func(w io.Writer) run.Runner { return run.Exec{Stdout: w, Stderr: w} },
		APISocket:          func(j *vmm.Jail) string { return j.SocketPath },
		ReclaimBelowMiB:    reclaimBelow,
	}, st)
	if err := m.Reconcile(ctx); err != nil {
		return fmt.Errorf("reconcile: %w", err)
	}
	slog.Info("reconciled", "data_dir", c.dataDir)

	ln, err := daemon.Listen(c.socket)
	if err != nil {
		return err
	}
	slog.Info("listening", "socket", c.socket, "version", version, "firecracker", fcVersion)
	// Watch and ReclaimLoop are joined before the deferred store close: a
	// reap Watch has begun finishes its cleanup and records the row, and a
	// squeeze releases its balloon, before the store goes.
	slog.Info("memory reclaim", "below_mib", reclaimBelow)
	wctx, stopLoops := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Add(2)
	go func() {
		defer loops.Done()
		m.Watch(wctx)
	}()
	go func() {
		defer loops.Done()
		m.ReclaimLoop(wctx)
	}()
	srv := daemon.New(m, daemon.Config{
		Version: api.VersionInfo{HVMD: version, Firecracker: fcVersion, Kernel: c.kernel},
		MaxBody: maxBody(c.maxContext),
	})
	if err := notifyReady(); err != nil {
		slog.Warn("notify systemd", "err", err)
	}
	err = srv.Serve(ctx, ln)
	stopLoops()
	loops.Wait()
	return err
}

// maxBody is the byte limit on a create request whose build context may
// hold maxContext bytes of files: the files plus an eighth for tar headers
// and padding, and 1 MiB for the spec.
func maxBody(maxContext int64) int64 {
	return maxContext + maxContext/8 + 1<<20
}

// notifyReady tells systemd that the socket is listening when hvmd runs as a
// Type=notify unit, so that `systemctl start` and `restart` return only once
// clients can connect. Outside systemd, NOTIFY_SOCKET is unset and it does
// nothing.
func notifyReady() error {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock == "" {
		return nil
	}
	conn, err := net.Dial("unixgram", sock)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte("READY=1"))
	return err
}
