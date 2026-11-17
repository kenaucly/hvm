// Package manager is hvmd's orchestration core: it creates, inspects and
// removes workspaces, keeping the store, the per-workspace directories and
// the host in step, and serialises actions on each workspace.
package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/internal/hostmem"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/network"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmunit"
)

var (
	// ErrBusy reports that another action on the workspace is in progress.
	ErrBusy = errors.New("workspace busy")
	// ErrState reports that the workspace is in the wrong state for the
	// action; it is wrapped as "wrong workspace state: workspace is <state>",
	// by Rebuild and Resize as "wrong workspace state: workspace is
	// suspended; run hvm stop first", or by Start as "wrong workspace state:
	// workspace has no host key; run hvm rebuild".
	ErrState = errors.New("wrong workspace state")
	// ErrInvalid wraps spec validation and build context errors: the request
	// itself is at fault.
	ErrInvalid = errors.New("invalid request")
	// ErrStuck reports that a workspace's unit was still active, or its
	// status could not be read, after it was killed. The workspace is
	// recorded stopped with last error "still active after kill", and its
	// jail and tap are left in place for the operator; Start and Remove
	// refuse it with ErrStuck until the unit is gone, then release both.
	ErrStuck = errors.New("unit still active after kill")
	// ErrQuota reports that creating the workspace would take its owner
	// past a Quota limit; it is wrapped as "quota exceeded: <limit>: <n> in
	// use, <m> requested, limit <l>". From Exec and Connect it is "quota
	// exceeded: sessions: <n> open", the owner being at Quota.Sessions.
	ErrQuota = errors.New("quota exceeded")
	// ErrGuest reports that the workspace's agent could not be reached, did
	// not speak the protocol or refused a Connect: "guest unreachable:
	// <detail>".
	ErrGuest = errors.New("guest unreachable")
	// ErrPort reports a Connect for a port other than 22: "port 22 only".
	ErrPort = errors.New("port 22 only")
	// ErrHook reports that a hook command exited with a status other than
	// 0 or ran past the hooks' timeout; a *HookError wraps it.
	ErrHook = errors.New("hook failed")
)

// Quota limits what one owner's workspaces may add up to, counted over all
// of them whatever their state: a stopped workspace keeps its disk and its
// place. A zero limit is no limit. Sessions is the most exec and connect
// sessions one owner may have open at once across all their workspaces,
// checked by Exec and Connect, not Create. SnapshotGiB is checked by
// Suspend and TakeSnapshot, not Create.
type Quota struct {
	Workspaces int
	VCPUs      int
	MemoryMiB  int
	DiskGiB    int
	// SnapshotGiB is the GiB one owner's snapshots may add up to: each
	// labelled snapshot at its disk and data sizes, and each suspended
	// workspace at its memory, rounded up to GiB.
	SnapshotGiB int
	Sessions    int
}

// uidBase is added to a workspace's network index to give its jailed
// Firecracker a uid and gid of its own.
const uidBase = 10000

// Config is the Manager's host configuration.
type Config struct {
	DataDir            string        // holds vms/<id> for each workspace
	Kernel             string        // guest kernel recorded for new workspaces
	Firecracker        string        // Firecracker binary
	Jailer             string        // jailer binary
	FirecrackerVersion string        // recorded for new workspaces
	ChrootBase         string        // default vmm.DefaultChrootBase; tests point it at a temp dir
	MaxContext         int64         // byte limit on an uploaded build context's files
	PollInterval       time.Duration // how often a VM's unit is polled
	Quota              Quota         // per-owner limits checked by Create, Sessions by Exec and Connect, SnapshotGiB by Suspend and TakeSnapshot
	Agent              string        // host path of hvm-agent, handed to image.DockerBuildx
	DefaultDNS         []string      // resolvers of a spec that names none; New defaults it to spec.DefaultDNS
	// NewRunner returns the runner for host commands, sending their output
	// to stdout. Production uses run.Exec{Stdout: w, Stderr: w}. It is called
	// with nil for commands whose output nobody reads.
	NewRunner func(stdout io.Writer) run.Runner
	// APISocket returns the Firecracker API socket of a jail; production uses
	// j.SocketPath.
	APISocket func(j *vmm.Jail) string
	// VsockSocket returns the vsock Unix socket of a jail and the uid that
	// must own it; production returns j.VsockPath and uid. nil means exactly
	// that, so hvmd need not set it; tests point it at a guesttest.Server
	// owned by the test's uid.
	VsockSocket func(j *vmm.Jail, uid int) (path string, owner int)
	// HostMemory returns the host's total and available memory in MiB. nil
	// means hostmem.Meminfo of hostmem.MeminfoPath; tests script it so that
	// no test reads /proc.
	HostMemory func() (totalMiB, availableMiB int, err error)
	// ProcessMemory returns the anonymous resident memory of process pid in
	// MiB. nil means hostmem.RssAnon of hostmem.StatusPath; tests script it.
	ProcessMemory func(pid int) (anonMiB int, err error)
	// ReclaimBelowMiB is the host's available memory, in MiB, below which
	// hvmd squeezes guests; 0 never does.
	ReclaimBelowMiB int
}

// Manager runs workspace actions for hvmd.
type Manager struct {
	cfg Config
	st  *store.Store

	// mu guards busy, squeezes, squeezed and unreleased, so that an action
	// taking the lock and a squeeze registering always see each other.
	mu         sync.Mutex
	busy       map[string]bool          // "<uid>/<name>" of each workspace an action holds
	squeezes   map[string]*registration // "<uid>/<name>" of each workspace a squeeze runs on
	squeezed   map[string]time.Time     // by workspace id, when its last squeeze that patched the balloon ended
	unreleased map[string]time.Time     // by workspace id, when a squeeze's patch back to 0 failed, until a retry succeeds

	// createMu serialises each quota check with the write that reserves it:
	// Create's insert, Rebuild's commit and UpdateSpec, Resize's UpdateSpec,
	// Suspend's record of the workspace as suspending, TakeSnapshot's
	// creating row. Two actions by one owner cannot both pass a limit with
	// one place left. It is taken after the workspace lock and never held
	// across a build, a disk's e2fsck and resize2fs, a snapshot or a copy:
	// the row reserves the new sizes, or the snapshot's place, first, and a
	// failed grow writes back what is on disk.
	createMu sync.Mutex

	sessionMu sync.Mutex
	sessions  map[int]int // open sessions per owner uid
}

// New returns a Manager over st, defaulting cfg.ChrootBase to
// vmm.DefaultChrootBase, cfg.DefaultDNS to spec.DefaultDNS,
// cfg.VsockSocket to the jail's VsockPath, cfg.HostMemory to the host's
// meminfo and cfg.ProcessMemory to the process's status file.
func New(cfg Config, st *store.Store) *Manager {
	if cfg.ChrootBase == "" {
		cfg.ChrootBase = vmm.DefaultChrootBase
	}
	if len(cfg.DefaultDNS) == 0 {
		cfg.DefaultDNS = slices.Clone(spec.DefaultDNS)
	}
	if cfg.VsockSocket == nil {
		cfg.VsockSocket = func(j *vmm.Jail, uid int) (string, int) { return j.VsockPath, uid }
	}
	if cfg.HostMemory == nil {
		cfg.HostMemory = func() (int, int, error) { return hostmem.Meminfo(hostmem.MeminfoPath) }
	}
	if cfg.ProcessMemory == nil {
		cfg.ProcessMemory = func(pid int) (int, error) { return hostmem.RssAnon(hostmem.StatusPath(pid)) }
	}
	return &Manager{
		cfg: cfg, st: st,
		busy: map[string]bool{}, squeezes: map[string]*registration{}, squeezed: map[string]time.Time{},
		unreleased: map[string]time.Time{},
		sessions:   map[int]int{},
	}
}

// lock claims ownerUID's workspace name for one action, returning ErrBusy at
// once if another action holds it. The workspace need not exist.
func (m *Manager) lock(ownerUID int, name string) (unlock func(), err error) {
	key := workspaceKey(ownerUID, name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy[key] {
		return nil, fmt.Errorf("%w: %s", ErrBusy, name)
	}
	m.busy[key] = true
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.busy, key)
	}, nil
}

// workspaceKey is "<uid>/<name>", the key of ownerUID's workspace name in
// m.busy and m.squeezes.
func workspaceKey(ownerUID int, name string) string {
	return strconv.Itoa(ownerUID) + "/" + name
}

// held reports whether an action holds ownerUID's workspace name, without
// claiming it.
func (m *Manager) held(ownerUID int, name string) bool {
	key := workspaceKey(ownerUID, name)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.busy[key]
}

// Get returns ownerUID's workspace called name, or store.ErrNotFound,
// without its memory, which only Inspect reads.
func (m *Manager) Get(ctx context.Context, ownerUID int, name string) (api.Workspace, error) {
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(ctx, w), nil
}

// Inspect returns ownerUID's workspace called name as Get does, with the
// memory its VM holds when it is running, which costs a call to systemd and,
// for a VM with a balloon device, to Firecracker; it is what hvm inspect
// shows.
func (m *Manager) Inspect(ctx context.Context, ownerUID int, name string) (api.Workspace, error) {
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	out := m.toAPI(ctx, w)
	out.Memory = m.memoryOf(ctx, w)
	return out, nil
}

// List returns ownerUID's workspaces, or every workspace when all is set,
// ordered by owner and name, without their memory, which only Inspect reads.
func (m *Manager) List(ctx context.Context, ownerUID int, all bool) ([]api.Workspace, error) {
	rows, err := m.st.List(ctx, ownerUID, all)
	if err != nil {
		return nil, err
	}
	out := make([]api.Workspace, len(rows))
	for i, w := range rows {
		out[i] = m.toAPI(ctx, w)
	}
	return out, nil
}

// stateError reports that the workspace is in state: starting, running,
// stopping, stopped, suspending or suspended.
func stateError(state string) error {
	return fmt.Errorf("%w: workspace is %s", ErrState, state)
}

// toAPI converts a store record to its API form, adding its network addresses,
// unit name, the ssh host key line read from <dir>/ssh_host_ed25519_key.pub,
// "" when the file is missing, and its secrets without their values, an empty
// list when they cannot be read, its hooks, whether on_create and
// on_data_create are pending, its env and workdir and its image's ENV and
// WORKDIR. An empty default user is reported as "root".
func (m *Manager) toAPI(ctx context.Context, w store.Workspace) api.Workspace {
	out := api.Workspace{
		ID: w.ID, Name: w.Name, OwnerUID: w.OwnerUID, Index: w.Idx,
		State: w.State, LastError: w.LastError,
		VCPUs: w.VCPUs, MemoryMiB: w.MemoryMiB, DiskGiB: w.DiskGiB, DNS: w.DNS,
		DataMount: w.DataMount, DataGiB: w.DataGiB,
		ImageTag: w.ImageTag, FirecrackerVersion: w.FirecrackerVersion, KernelPath: w.KernelPath,
		CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt,
		Unit:              vmunit.UnitName(w.ID) + ".service",
		DefaultUser:       w.DefaultUser,
		Hooks:             w.Hooks,
		CreatePending:     w.CreatePending,
		DataCreatePending: w.DataCreatePending,
		ContextDigest:     w.ContextDigest,
		AgentProtocol:     w.AgentProtocol,
		Env:               w.Env,
		Workdir:           w.Workdir,
		ImageEnv:          w.ImageEnv,
		ImageWorkdir:      w.ImageWorkdir,
	}
	if out.DefaultUser == "" {
		out.DefaultUser = "root"
	}
	infos, err := m.secretInfos(ctx, w.ID)
	if err != nil {
		slog.Warn("read secrets", "workspace", w.ID, "err", err)
	}
	out.Secrets = infos
	if pub, err := os.ReadFile(hostKeyPath(m.dir(w.ID)) + ".pub"); err == nil {
		out.HostKey = strings.TrimSpace(string(pub))
	}
	// The store only hands out indexes PlanFor accepts.
	if plan, err := network.PlanFor(w.Idx); err == nil {
		out.Address = plan.GuestAddr.String()
		out.Gateway = plan.Gateway.String()
	}
	return out
}

// dir returns the directory holding workspace id's files.
func (m *Manager) dir(id string) string {
	return filepath.Join(m.cfg.DataDir, "vms", id)
}

// jailConfig returns the jail that runs w's Firecracker, as uid and gid
// 10000+index, with <dir>/data.ext4 as its data disk when w has one.
func (m *Manager) jailConfig(w store.Workspace) vmm.JailConfig {
	jc := vmm.JailConfig{
		ID:             w.ID,
		JailerBin:      m.cfg.Jailer,
		FirecrackerBin: m.cfg.Firecracker,
		ChrootBase:     m.cfg.ChrootBase,
		UID:            uidBase + w.Idx,
		GID:            uidBase + w.Idx,
		KernelPath:     w.KernelPath,
		RootfsPath:     filepath.Join(m.dir(w.ID), "rootfs.ext4"),
	}
	if hasData(w) {
		jc.DataPath = filepath.Join(m.dir(w.ID), "data.ext4")
	}
	return jc
}

// hasData reports whether w has a data disk; the jail and the machine
// config both follow it, so they cannot disagree.
func hasData(w store.Workspace) bool { return w.DataMount != "" }
