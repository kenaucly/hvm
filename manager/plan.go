package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/store"
)

// Plan answers the steps hvm apply runs to bring ownerUID's workspace name
// to req: create, stop, rebuild, resize, secrets and start, each present
// when needed, in that order. It holds the workspace lock while it reads the
// row and writes nothing.
//
// An unknown name plans create then start, since create carries the whole
// spec. Otherwise the rebuild reason is the first that holds of an empty
// recorded context digest, a recorded agent protocol other than
// wire.Protocol, a context digest other than req's, a build-secrets digest
// other than req's, a data disk the spec adds, a data disk the spec drops and
// a data.ext4 missing from the workspace's directory. An empty recorded
// build-secrets digest matches only an empty one in req, so a Dockerfile that
// mounts no secret plans no rebuild for one; a recorded protocol of 0,
// unknown, plans no rebuild for the agent. DropsData is the row's mount
// whenever the spec drops its data disk, whatever the reason and whether or
// not req.DropData is set, so apply can refuse before it stops anything.
// Without a rebuild, the fields Resize would change make a resize step. A
// running or suspended workspace is stopped before either, and one with
// on_create or on_data_create pending is stopped and started again, the
// reason naming on_create when both are; a suspended one with nothing to
// change is left as it is. When no create or rebuild carries them, the
// secrets step is planned with the reason "N declared" when the spec declares
// any, and "none declared, N stored" when it declares none and the workspace
// stores N rows, which the step clears, else "none declared, delivery
// pending" when the workspace stores none and its secrets_pending flag is
// set, so an apply whose clearing failed at delivery or in on_secrets retries
// it. Start is planned unless req.NoStart when the workspace is stopped now
// or a stop is planned.
//
// A workspace in a transient state fails with ErrState; an invalid spec, a
// spec naming another workspace and a shrink of either disk with an error
// wrapping ErrInvalid, as Rebuild answers them.
func (m *Manager) Plan(ctx context.Context, ownerUID int, name string, req api.PlanRequest) (api.Plan, error) {
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Plan{}, err
	}
	defer unlock()
	sp, err := specFromCreate(req.Spec, m.cfg.DefaultDNS)
	if err != nil {
		return api.Plan{}, err
	}
	steps := []api.PlanStep{}
	w, err := m.st.Get(ctx, ownerUID, name)
	if errors.Is(err, store.ErrNotFound) {
		steps = append(steps, api.PlanStep{Op: "create", Reason: "no such workspace"})
		if !req.NoStart {
			steps = append(steps, api.PlanStep{Op: "start"})
		}
		return api.Plan{Steps: steps}, nil
	}
	if err != nil {
		return api.Plan{}, err
	}
	switch w.State {
	case store.StateStopped, store.StateRunning, store.StateSuspended:
	default:
		return api.Plan{}, stateError(w.State)
	}
	// The plan is the same whether req.DropData is set or not: the dropped
	// disk becomes the rebuild reason, and the CLI asks for the flag.
	u, seed, drop, err := planUpdate(w, sp, true)
	if err != nil {
		return api.Plan{}, err
	}
	var plan api.Plan
	rebuild := ""
	switch {
	case w.ContextDigest == "":
		rebuild = "image unknown"
	case w.AgentProtocol != 0 && w.AgentProtocol != wire.Protocol:
		rebuild = "agent outdated"
	case w.ContextDigest != req.ContextDigest:
		rebuild = "build context changed"
	case w.BuildSecretsDigest != req.BuildSecretsDigest:
		rebuild = "build secret changed"
	case seed:
		rebuild = "hvm.yaml adds a data disk"
	case drop:
		rebuild = "data disk dropped; " + w.DataMount + " will be lost"
	case hasData(w):
		_, err := os.Stat(filepath.Join(m.dir(w.ID), "data.ext4"))
		if errors.Is(err, fs.ErrNotExist) {
			rebuild = "data disk is missing"
		} else if err != nil {
			return api.Plan{}, fmt.Errorf("plan: %w", err)
		}
	}
	if drop {
		plan.DropsData = w.DataMount
	}
	resize := ""
	if rebuild == "" {
		resize = resizeChanges(w, u)
	}
	switch {
	case w.State == store.StateStopped:
	case rebuild != "" || resize != "" || w.State == store.StateSuspended && (w.CreatePending || w.DataCreatePending):
		steps = append(steps, api.PlanStep{Op: "stop", Reason: "workspace is " + w.State})
	case w.CreatePending:
		steps = append(steps, api.PlanStep{Op: "stop", Reason: "on_create pending"})
	case w.DataCreatePending:
		steps = append(steps, api.PlanStep{Op: "stop", Reason: "on_data_create pending"})
	}
	stopped := w.State == store.StateStopped || len(steps) > 0
	if rebuild != "" {
		steps = append(steps, api.PlanStep{Op: "rebuild", Reason: rebuild})
	}
	if resize != "" {
		steps = append(steps, api.PlanStep{Op: "resize", Reason: resize})
	}
	if rebuild == "" && len(req.Spec.Secrets) > 0 {
		steps = append(steps, api.PlanStep{Op: "secrets", Reason: strconv.Itoa(len(req.Spec.Secrets)) + " declared"})
	} else if rebuild == "" {
		rows, err := m.st.Secrets(ctx, w.ID)
		if err != nil {
			return api.Plan{}, fmt.Errorf("plan: %w", err)
		}
		if len(rows) > 0 {
			steps = append(steps, api.PlanStep{Op: "secrets", Reason: "none declared, " + strconv.Itoa(len(rows)) + " stored"})
		} else if w.SecretsPending {
			steps = append(steps, api.PlanStep{Op: "secrets", Reason: "none declared, delivery pending"})
		}
	}
	if stopped && !req.NoStart {
		steps = append(steps, api.PlanStep{Op: "start"})
	}
	plan.Steps = steps
	return plan, nil
}

// resizeChanges lists the fields u changes in w as Resize compares them, in
// the order vcpus, memory_mib, disk_gib, data.size_gib, data.mount, dns,
// hooks, env and workdir, joined by ", ", or "" when none changes: the sizes
// and the mount as "name old to new", the rest by name. The data disk fields
// count only when both have a disk: any other data change is a rebuild.
func resizeChanges(w store.Workspace, u store.SpecUpdate) string {
	var out []string
	num := func(name string, was, now int) {
		if was != now {
			out = append(out, fmt.Sprintf("%s %d to %d", name, was, now))
		}
	}
	num("vcpus", w.VCPUs, u.VCPUs)
	num("memory_mib", w.MemoryMiB, u.MemoryMiB)
	num("disk_gib", w.DiskGiB, u.DiskGiB)
	if hasData(w) && u.DataMount != "" {
		num("data.size_gib", w.DataGiB, u.DataGiB)
		if w.DataMount != u.DataMount {
			out = append(out, "data.mount "+w.DataMount+" to "+u.DataMount)
		}
	}
	if !slices.Equal(w.DNS, u.DNS) {
		out = append(out, "dns")
	}
	if !hooksEqual(w.Hooks, u.Hooks) {
		out = append(out, "hooks")
	}
	if !maps.Equal(w.Env, u.Env) {
		out = append(out, "env")
	}
	if w.Workdir != u.Workdir {
		out = append(out, "workdir")
	}
	return strings.Join(out, ", ")
}
