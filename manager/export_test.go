package manager

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm/fcapi"
)

// ShortenStopTimings sets Stop's default grace and the wait for a killed unit
// to d until t ends.
func ShortenStopTimings(t testing.TB, d time.Duration) {
	grace, kill := defaultStopGrace, killWait
	defaultStopGrace, killWait = d, d
	t.Cleanup(func() { defaultStopGrace, killWait = grace, kill })
}

// ShortenConfigureTimeout sets configureTimeout, the bound of a boot's
// configure stage and of the memory reads and balloon patches, to d until t
// ends.
func ShortenConfigureTimeout(t testing.TB, d time.Duration) {
	was := configureTimeout
	configureTimeout = d
	t.Cleanup(func() { configureTimeout = was })
}

// ShortenAgentTimeout sets the wait for a booted guest's agent to d until t
// ends.
func ShortenAgentTimeout(t testing.TB, d time.Duration) {
	was := agentReadyTimeout
	agentReadyTimeout = d
	t.Cleanup(func() { agentReadyTimeout = was })
}

// ShortenSnapshotTimeout bounds a suspend's snapshot create by d, whatever
// the memory size, until t ends.
func ShortenSnapshotTimeout(t testing.TB, d time.Duration) {
	was := snapshotTimeout
	snapshotTimeout = func(int) time.Duration { return d }
	t.Cleanup(func() { snapshotTimeout = was })
}

// SetClocksourcePath points the host clocksource file a resume reads at path
// until t ends.
func SetClocksourcePath(t testing.TB, path string) {
	was := clocksourcePath
	clocksourcePath = path
	t.Cleanup(func() { clocksourcePath = was })
}

// SnapshotTimeout is snapshotTimeout.
func SnapshotTimeout(memoryMiB int) time.Duration { return snapshotTimeout(memoryMiB) }

// KernelRelease is kernelRelease.
var KernelRelease = kernelRelease

// Lock takes ownerUID's workspace lock as an action does.
func Lock(m *Manager, ownerUID int, name string) (unlock func(), err error) {
	return m.lock(ownerUID, name)
}

// PlanUpdate is planUpdate, the diff rebuild and resize share.
func PlanUpdate(w store.Workspace, sp spec.Workspace, dropData bool) (u store.SpecUpdate, seed, drop bool, err error) {
	return planUpdate(w, sp, dropData)
}

// ApplyUpdate is applyUpdate.
func ApplyUpdate(w store.Workspace, u store.SpecUpdate) store.Workspace {
	return applyUpdate(w, u)
}

// SpecUpdateOf is specUpdateOf.
func SpecUpdateOf(w store.Workspace) store.SpecUpdate { return specUpdateOf(w) }

// CheckSnapshotQuota is m.checkSnapshotQuota.
func CheckSnapshotQuota(m *Manager, ctx context.Context, w store.Workspace, request int) error {
	return m.checkSnapshotQuota(ctx, w, request)
}

// IdentityOf is identityOf.
func IdentityOf(w store.Workspace) wire.Identity { return identityOf(w) }

// CheckSetupFrame is checkSetupFrame.
func CheckSetupFrame(w store.Workspace, rows []store.Secret) error { return checkSetupFrame(w, rows) }

// SetupFromRows is setupFromRows.
func SetupFromRows(w store.Workspace, rows []store.Secret) wire.Setup {
	return setupFromRows(w, rows)
}

// CreateMuFree reports whether no action holds m's create lock, the lock
// every quota check takes.
func CreateMuFree(m *Manager) bool {
	if !m.createMu.TryLock() {
		return false
	}
	m.createMu.Unlock()
	return true
}

// ShortenReclaimTimings sets a squeeze's inflation timeout, its poll
// interval and the rest after a squeeze to inflate, poll and rest until t
// ends.
func ShortenReclaimTimings(t testing.TB, inflate, poll, rest time.Duration) {
	wasInflate, wasPoll, wasRest := reclaimInflateTimeout, reclaimPoll, reclaimRest
	reclaimInflateTimeout, reclaimPoll, reclaimRest = inflate, poll, rest
	t.Cleanup(func() { reclaimInflateTimeout, reclaimPoll, reclaimRest = wasInflate, wasPoll, wasRest })
}

// PlanSqueeze is planSqueeze.
func PlanSqueeze(memoryMiB, hostMiB int, st fcapi.BalloonStats) (targetMiB, gainMiB int) {
	return planSqueeze(memoryMiB, hostMiB, st)
}

// Squeeze is m.squeeze.
func Squeeze(m *Manager, ctx context.Context, w store.Workspace, wait bool) (freedMiB int, reclaimed bool, err error) {
	return m.squeeze(ctx, w, wait)
}

// SettleSqueeze is m.settleSqueeze.
func (m *Manager) SettleSqueeze(ownerUID int, name string) { m.settleSqueeze(ownerUID, name) }

// ReclaimOnce is m.reclaimOnce.
func ReclaimOnce(m *Manager, ctx context.Context) { m.reclaimOnce(ctx) }

// ShortenReclaimInterval sets the interval between ReclaimLoop's passes to
// d until t ends.
func ShortenReclaimInterval(t testing.TB, d time.Duration) {
	was := reclaimInterval
	reclaimInterval = d
	t.Cleanup(func() { reclaimInterval = was })
}

// MarkSqueezed records a squeeze of the workspace with id as ended now.
func MarkSqueezed(m *Manager, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.squeezed[id] = time.Now()
}

// SqueezedIDs returns the ids of the workspaces m.squeezed holds, sorted.
func SqueezedIDs(m *Manager) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.squeezed))
}

// MarkUnreleased records the workspace with id as left with its balloon
// inflated by a squeeze whose patch back to 0 failed.
func MarkUnreleased(m *Manager, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unreleased[id] = time.Now()
}

// UnreleasedIDs returns the ids of the workspaces m.unreleased holds,
// sorted.
func UnreleasedIDs(m *Manager) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.unreleased))
}
