package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/store"
)

// Clone makes ownerUID's workspace name from the owner's snapshot labelled
// label and registers it stopped: its row takes the snapshot's spec, default
// user, secrets, hooks, context digest, image ENV and WORKDIR, env and
// workdir and whether on_create and on_data_create are pending, a network
// index and address of its own as any new workspace does, and the image tag,
// kernel and Firecracker version a create records now; its directory gets
// copies of the snapshot's root disk, its data disk when it has one and its
// ssh host key pair. The first start gives the guest its own name and
// address. A name that does not match spec.NamePattern fails with ErrInvalid;
// a label the owner does not have, or whose snapshot is still being taken, as
// "snapshot <label> not found"; a workspace past the owner's quota with
// ErrQuota; a name the owner already uses with store.ErrExists as "workspace
// <name> already exists". A failed copy fails as "copy: <error>". A failure
// after the row is recorded removes the row and the directory again; there is
// no image to remove.
func (m *Manager) Clone(ctx context.Context, ownerUID int, label, name string) (api.Workspace, error) {
	if !spec.NamePattern.MatchString(name) {
		return api.Workspace{}, fmt.Errorf("%w: name: must match %s, got %q", ErrInvalid, spec.NamePattern, name)
	}
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	defer unlock()
	sn, err := m.readySnapshot(ctx, ownerUID, label)
	if err != nil {
		return api.Workspace{}, err
	}
	secrets, err := m.st.SnapshotSecrets(ctx, sn.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	w, err := m.insert(ctx, store.Workspace{
		Name:               name,
		OwnerUID:           ownerUID,
		VCPUs:              sn.VCPUs,
		MemoryMiB:          sn.MemoryMiB,
		DiskGiB:            sn.DiskGiB,
		DNS:                sn.DNS,
		DataMount:          sn.DataMount,
		DataGiB:            sn.DataGiB,
		ImageTag:           "hvm/" + strconv.Itoa(ownerUID) + "/" + name,
		FirecrackerVersion: m.cfg.FirecrackerVersion,
		KernelPath:         m.cfg.Kernel,
		Hooks:              sn.Hooks,
		CreatePending:      sn.CreatePending,
		DataCreatePending:  sn.DataCreatePending,
		ContextDigest:      sn.ContextDigest,
		BuildSecretsDigest: sn.BuildSecretsDigest,
		AgentProtocol:      sn.AgentProtocol,
		ImageEnv:           sn.ImageEnv,
		ImageWorkdir:       sn.ImageWorkdir,
		Env:                sn.Env,
		Workdir:            sn.Workdir,
	}, secrets)
	if errors.Is(err, store.ErrExists) {
		return api.Workspace{}, &nameError{name: name, err: err}
	}
	if err != nil {
		return api.Workspace{}, err
	}
	// Detach from the request: a client that goes away must not leave a
	// row without its disks behind.
	bg := context.WithoutCancel(ctx)
	dir := m.dir(w.ID)
	if err = copyDisks(m.snapshotDir(sn.ID), dir, hasData(w)); err != nil {
		err = fmt.Errorf("copy: %w", err)
	} else {
		err = m.st.SetDefaultUser(bg, w.ID, sn.DefaultUser)
	}
	if err != nil {
		return api.Workspace{}, errors.Join(err, os.RemoveAll(dir), m.st.Delete(bg, w.ID))
	}
	w.DefaultUser = sn.DefaultUser
	return m.toAPI(bg, w), nil
}

// readySnapshot returns ownerUID's snapshot labelled label. A label the
// owner does not have, or one whose snapshot is still being taken, fails
// as "snapshot <label> not found".
func (m *Manager) readySnapshot(ctx context.Context, ownerUID int, label string) (store.Snapshot, error) {
	sn, err := m.st.GetSnapshot(ctx, ownerUID, label)
	if err == nil && sn.State != store.SnapshotStateReady {
		err = store.ErrSnapshotNotFound
	}
	if err != nil {
		return store.Snapshot{}, labelled(label, err)
	}
	return sn, nil
}

// nameError is store.ErrExists with the workspace's name put in, "workspace
// demo already exists".
type nameError struct {
	name string
	err  error
}

func (e *nameError) Error() string { return "workspace " + e.name + " already exists" }

func (e *nameError) Unwrap() error { return e.err }
