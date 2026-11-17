// Package api defines the JSON types and paths of hvmd's HTTP API, shared by
// the daemon and its clients.
package api

import "time"

// API paths. Per-workspace routes append "/{name}", and "/{name}/start",
// "/{name}/suspend", "/{name}/stop", "/{name}/rebuild", "/{name}/resize",
// "/{name}/restore", "/{name}/secrets", "/{name}/logs", "/{name}/exec" or
// "/{name}/connect" for actions, to PathWorkspaces. Per-snapshot routes
// append "/{label}", and "/{label}/clone" to make a workspace from one, to
// PathSnapshots.
const (
	PathVersion    = "/v1/version"
	PathWorkspaces = "/v1/workspaces"
	PathSnapshots  = "/v1/snapshots"
	PathSSHKey     = "/v1/ssh-key"
)

// ExecUpgrade is the Upgrade token of POST /v1/workspaces/{name}/exec, whose
// body is a wire.ExecRequest. The request carries "Connection: Upgrade" and
// "Upgrade: hvm-exec/2"; a 101 response switches the connection to a stream
// of wire frames in both directions. The version moves with the stream's
// format, not with the agent protocol: /2 is the stream of Credit frames and
// pty sessions, unchanged since agent protocol 2, so a CLI and an hvmd whose
// streams differ refuse each other at the upgrade rather than fail inside
// the stream.
const ExecUpgrade = "hvm-exec/2"

// ConnectUpgrade is the Upgrade token of POST /v1/workspaces/{name}/connect,
// whose body is a ConnectRequest. The request carries "Connection: Upgrade"
// and "Upgrade: hvm-connect/1"; a 101 response switches the connection to a
// plain byte stream to the guest port in both directions.
const ConnectUpgrade = "hvm-connect/1"

// ConnectRequest is the body of a connect request: the guest port to reach,
// which must be 22.
type ConnectRequest struct {
	Port int `json:"port"`
}

// Resources sizes a workspace microVM. A nil field takes the spec package's
// default; a field given as 0 is invalid, like any other out-of-range value.
type Resources struct {
	VCPUs     *int `json:"vcpus,omitempty"`
	MemoryMiB *int `json:"memory_mib,omitempty"`
	DiskGiB   *int `json:"disk_gib,omitempty"`
}

// Int returns a pointer to v, for filling Resources.
func Int(v int) *int { return &v }

// Network configures guest networking.
type Network struct {
	DNS []string `json:"dns"`
}

// Hooks are the shell commands a workspace runs in the guest: OnCreate once
// per root disk, after create and after each rebuild; OnDataCreate once per
// data disk, at the first start after it is made; OnStart after every boot;
// OnSecrets after hvm secrets delivers to a running workspace. An empty
// list is the same as none. Timeout, a Go duration string, limits each
// command; empty means no limit. Env, the hooks.env key, adds variables to
// every hook command's environment, and Workdir, the hooks.workdir key, an
// absolute path or one under ~/, is the directory every hook command runs
// in; both follow the rules of the top-level env and workdir.
type Hooks struct {
	Timeout      string            `json:"timeout,omitempty" yaml:"timeout"`
	OnCreate     []string          `json:"on_create,omitempty" yaml:"on_create"`
	OnDataCreate []string          `json:"on_data_create,omitempty" yaml:"on_data_create"`
	OnStart      []string          `json:"on_start,omitempty" yaml:"on_start"`
	OnSecrets    []string          `json:"on_secrets,omitempty" yaml:"on_secrets"`
	Env          map[string]string `json:"env,omitempty" yaml:"env"`
	Workdir      string            `json:"workdir,omitempty" yaml:"workdir"`
}

// IsZero reports whether every hook is empty and no timeout, env or workdir
// is set.
func (h Hooks) IsZero() bool {
	return h.Timeout == "" && len(h.OnCreate) == 0 && len(h.OnDataCreate) == 0 && len(h.OnStart) == 0 && len(h.OnSecrets) == 0 &&
		len(h.Env) == 0 && h.Workdir == ""
}

// DataSpec declares the persistent data disk. The key opts in: a nil
// DataSpec means no data disk, while an empty Mount or a nil SizeGiB takes
// the spec package's default.
type DataSpec struct {
	Mount   string `json:"mount"`
	SizeGiB *int   `json:"size_gib,omitempty"`
}

// CreateSpec is the workspace a create, rebuild or resize request asks for;
// an empty Dockerfile or Network and nil Resources fields take the spec
// package's defaults. Resize ignores Dockerfile.
type CreateSpec struct {
	Name       string    `json:"name"`
	Dockerfile string    `json:"dockerfile"` // relative to the context; default "Dockerfile.hvm"
	Resources  Resources `json:"resources"`
	Network    Network   `json:"network"`
	Data       *DataSpec `json:"data,omitempty"` // nil for no data disk
	Secrets    []Secret  `json:"secrets,omitempty"`
	Hooks      Hooks     `json:"hooks,omitzero"` // left out when IsZero

	// Env is the YAML's env, its values unexpanded, and Workdir its
	// workdir, "" when unset.
	Env     map[string]string `json:"env,omitempty"`
	Workdir string            `json:"workdir,omitempty"`
}

// PlanRequest is the body of a plan request: the spec, build-context digest
// and build-secrets digest hvm apply would converge the workspace to, and
// the flags that allow a rebuild to drop the data disk and keep the
// workspace stopped.
type PlanRequest struct {
	Spec          CreateSpec `json:"spec"`
	ContextDigest string     `json:"context_digest"`
	// BuildSecretsDigest is image.SecretsDigest of the values of the
	// secrets the Dockerfile mounts, "" when it mounts none.
	BuildSecretsDigest string `json:"build_secrets_digest"`
	DropData           bool   `json:"drop_data"`
	NoStart            bool   `json:"no_start"`
}

// PlanStep is one step of a Plan: its op and, when there is one, why the
// step is needed.
type PlanStep struct {
	Op     string `json:"op"`
	Reason string `json:"reason,omitempty"`
}

// Plan is the answer to a plan request: the steps hvm apply runs, each op
// one of create, stop, rebuild, resize, secrets and start, in that order,
// which is the order the steps run in. DropsData is the guest mount path
// of a data disk a planned rebuild drops, empty otherwise.
type Plan struct {
	Steps     []PlanStep `json:"steps"`
	DropsData string     `json:"drops_data,omitempty"`
}

// Secret is one secret as create, rebuild and the secrets route carry it.
// Value marshals as base64. Path, when set, is where the guest also gets a
// copy, owned by Owner, or the default user when Owner is empty, with Mode,
// or 0600 when Mode is empty. SSHKey says the value is an unencrypted
// private key, OpenSSH or PEM, for the in-guest ssh agent. BuildOnly says
// the value is for the image build alone, never stored nor delivered to the
// guest.
type Secret struct {
	Name      string `json:"name"`
	Export    bool   `json:"export"` // also a variable in login shells and hvm exec
	SSHKey    bool   `json:"ssh_key,omitempty"`
	BuildOnly bool   `json:"build_only,omitempty"`
	Path      string `json:"path,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Value     []byte `json:"value"`
}

// SecretInfo is a secret as GET reports it: never the value.
type SecretInfo struct {
	Name   string `json:"name"`
	Export bool   `json:"export"`
	SSHKey bool   `json:"ssh_key,omitempty"`
	Path   string `json:"path,omitempty"`
	Owner  string `json:"owner,omitempty"`
	Mode   string `json:"mode,omitempty"`
}

// SecretsRequest is the body of PUT /v1/workspaces/{name}/secrets.
type SecretsRequest struct {
	Secrets []Secret `json:"secrets"`
}

// Workspace is a workspace as the API reports it.
type Workspace struct {
	ID                 string       `json:"id"`
	Name               string       `json:"name"`
	OwnerUID           int          `json:"owner_uid"`
	Index              int          `json:"index"`
	State              string       `json:"state"`
	LastError          string       `json:"last_error"`
	VCPUs              int          `json:"vcpus"`
	MemoryMiB          int          `json:"memory_mib"`
	DiskGiB            int          `json:"disk_gib"`
	DNS                []string     `json:"dns"`
	DataMount          string       `json:"data_mount"` // the data disk's mount path, "" when the workspace has none
	DataGiB            int          `json:"data_gib"`   // the data disk's size, 0 when the workspace has none
	ImageTag           string       `json:"image_tag"`
	FirecrackerVersion string       `json:"firecracker_version"`
	KernelPath         string       `json:"kernel_path"`
	CreatedAt          time.Time    `json:"created_at"`
	UpdatedAt          time.Time    `json:"updated_at"`
	Address            string       `json:"address"`      // the guest's address with prefix, e.g. "172.16.0.2/30"
	Gateway            string       `json:"gateway"`      // the host side of the guest's link, e.g. "172.16.0.1"
	Unit               string       `json:"unit"`         // the VM's systemd unit, "hvm-vm-<id>.service"
	DefaultUser        string       `json:"default_user"` // the user hvm ssh and exec default to; "root" when the image sets none
	HostKey            string       `json:"host_key"`     // the guest sshd's public host key line, "" when the workspace has none
	Secrets            []SecretInfo `json:"secrets"`      // the workspace's secrets, without values
	Hooks              Hooks        `json:"hooks"`
	CreatePending      bool         `json:"create_pending"`      // on_create has yet to finish with every command at 0
	DataCreatePending  bool         `json:"data_create_pending"` // on_data_create has yet to finish with every command at 0
	ContextDigest      string       `json:"context_digest"`      // the digest of the build context it was built from, "" when not recorded
	AgentProtocol      int          `json:"agent_protocol"`      // the wire protocol of the agent baked into its image, 0 when not recorded

	// Env and Workdir are the YAML's env, its values unexpanded, and its
	// workdir, "" when unset; ImageEnv is the image's ENV as NAME=value in
	// the image's order and ImageWorkdir its WORKDIR, "" when it sets none.
	Env          map[string]string `json:"env,omitempty"`
	Workdir      string            `json:"workdir,omitempty"`
	ImageEnv     []string          `json:"image_env,omitempty"`
	ImageWorkdir string            `json:"image_workdir,omitempty"`

	// Memory is what the host holds for a running workspace, reported only
	// by a GET of one workspace with memory=1, which hvm inspect sends; nil
	// otherwise, and when the workspace is not running or the figures
	// cannot be read.
	Memory *Memory `json:"memory,omitempty"`
}

// Memory is the memory of a running workspace's VM: the anonymous resident
// memory its Firecracker process holds on the host, in MiB, whether the VM
// has a balloon device, and, for a VM with one, the guest's total, available,
// cache and free memory in MiB as its balloon last reported them.
type Memory struct {
	HostMiB           int  `json:"host_mib"`
	Balloon           bool `json:"balloon"`
	GuestTotalMiB     *int `json:"guest_total_mib,omitempty"`
	GuestAvailableMiB *int `json:"guest_available_mib,omitempty"`
	GuestCacheMiB     *int `json:"guest_cache_mib,omitempty"`
	GuestFreeMiB      *int `json:"guest_free_mib,omitempty"`
}

// Snapshot is one labelled snapshot as the API reports it: copies of a
// workspace's disks on the host, with the spec, default user and secrets it
// had when the snapshot was taken.
type Snapshot struct {
	Label         string    `json:"label"`
	OwnerUID      int       `json:"owner_uid"`
	Source        string    `json:"source"`   // the workspace's name when it was taken
	State         string    `json:"state"`    // "creating" or "ready"
	SizeGiB       int       `json:"size_gib"` // DiskGiB plus DataGiB
	CreatedAt     time.Time `json:"created_at"`
	VCPUs         int       `json:"vcpus"`
	MemoryMiB     int       `json:"memory_mib"`
	DiskGiB       int       `json:"disk_gib"`
	DNS           []string  `json:"dns"`
	DataMount     string    `json:"data_mount,omitempty"`
	DataGiB       int       `json:"data_gib,omitempty"`
	DefaultUser   string    `json:"default_user,omitempty"`
	ContextDigest string    `json:"context_digest,omitempty"` // the workspace's build-context digest when it was taken
}

// SnapshotRequest is the body of POST /v1/snapshots: the workspace to copy
// and the label to keep the copy under.
type SnapshotRequest struct {
	Workspace string `json:"workspace"`
	Label     string `json:"label"`
}

// CloneRequest is the body of POST /v1/snapshots/{label}/clone: the name of
// the workspace to make.
type CloneRequest struct {
	Name string `json:"name"`
}

// RestoreRequest is the body of POST /v1/workspaces/{name}/restore: the
// label of the snapshot whose disks replace the workspace's.
type RestoreRequest struct {
	Label string `json:"label"`
}

// Reclaim is the answer to a reclaim request: the workspace squeezed, the
// MiB of host memory its VM gave back, and whether the balloon was inflated
// at all, false when the guest had nothing to reclaim.
type Reclaim struct {
	Name      string `json:"name"`
	FreedMiB  int    `json:"freed_mib"`
	Reclaimed bool   `json:"reclaimed"`
}

// SSHKey is an owner's ssh keypair, as GET /v1/ssh-key returns it.
type SSHKey struct {
	Private string `json:"private"` // OpenSSH PEM
	Public  string `json:"public"`  // one authorized-keys line
}

// VersionInfo reports the versions of hvmd and the VM components it runs.
type VersionInfo struct {
	HVMD        string `json:"hvmd"`
	Firecracker string `json:"firecracker"`
	Kernel      string `json:"kernel"`
}

// ErrorResponse is the body of every failed request.
type ErrorResponse struct {
	Error string `json:"error"`
}

// CreateEvent is one line of the JSON stream of every streamed route,
// create, rebuild, start and secrets: build or hook output, then either the
// resulting workspace or an error.
type CreateEvent struct {
	Log       string     `json:"log,omitempty"`
	Workspace *Workspace `json:"workspace,omitempty"`
	Error     string     `json:"error,omitempty"`
	// Unchanged says a secrets delivery found the secrets as stored and
	// changed nothing.
	Unchanged bool `json:"unchanged,omitempty"`
}
