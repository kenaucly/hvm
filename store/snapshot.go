package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kenaucly/hvm/api"
)

// Snapshot is one persisted labelled snapshot: the spec, default user and
// secrets of the workspace it was taken from, beside copies of its disks.
// Source is that workspace's name at the time, kept as text only so the
// workspace can go.
type Snapshot struct {
	ID, Label, Source, State  string
	OwnerUID                  int
	VCPUs, MemoryMiB, DiskGiB int
	DNS                       []string // stored as a JSON array
	DataMount                 string
	DataGiB                   int
	DefaultUser               string
	CreatedAt                 time.Time // UTC
	Hooks                     api.Hooks // stored as JSON, "" when zero
	// CreatePending carries the workspace's flag that the on_create hook
	// still has to run for the root disk.
	CreatePending bool
	// ContextDigest carries the workspace's build-context digest, "" when
	// it had none recorded.
	ContextDigest string
	// BuildSecretsDigest carries the workspace's build-secrets digest, ""
	// when it had none recorded.
	BuildSecretsDigest string
	// AgentProtocol carries the workspace's agent protocol, 0 when it had
	// none recorded.
	AgentProtocol int
	// DataCreatePending carries the workspace's flag that the
	// on_data_create hook still has to run for the data disk.
	DataCreatePending bool
	// ImageEnv and ImageWorkdir carry the image's ENV and WORKDIR the
	// workspace recorded, Env and Workdir its env and workdir keys.
	ImageEnv     []string // stored as a JSON array, "" when empty
	ImageWorkdir string
	Env          map[string]string // stored as a JSON object, "" when empty
	Workdir      string
}

// snapshotColumns lists the snapshots columns in the order scanSnapshot
// reads them.
const snapshotColumns = `id, owner_uid, label, source, state, vcpus, memory_mib, disk_gib,
	dns, data_mount, data_gib, default_user, created_at, hooks, create_pending, context_digest, build_secrets_digest, agent_protocol,
	data_create_pending, image_env, image_workdir, env, workdir`

// CreateSnapshot inserts sn in state "creating" with a fresh id and its
// secrets in one transaction, writing its Hooks, CreatePending,
// ContextDigest, BuildSecretsDigest, AgentProtocol, DataCreatePending,
// ImageEnv, ImageWorkdir, Env and Workdir as given, or returns
// ErrSnapshotExists when the owner has the label, and returns the stored
// record.
func (s *Store) CreateSnapshot(ctx context.Context, sn Snapshot, secrets []Secret) (Snapshot, error) {
	id, err := newID()
	if err != nil {
		return Snapshot{}, err
	}
	dns, err := json.Marshal(sn.DNS)
	if err != nil {
		return Snapshot{}, err
	}
	hooks, err := hooksJSON(sn.Hooks)
	if err != nil {
		return Snapshot{}, err
	}
	imageEnv, err := listJSON(sn.ImageEnv)
	if err != nil {
		return Snapshot{}, err
	}
	env, err := mapJSON(sn.Env)
	if err != nil {
		return Snapshot{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE via _txlock
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM snapshots WHERE owner_uid = ? AND label = ?", sn.OwnerUID, sn.Label).Scan(&n); err != nil {
		return Snapshot{}, err
	}
	if n > 0 {
		return Snapshot{}, ErrSnapshotExists
	}
	sn.ID, sn.State, sn.CreatedAt = id, SnapshotStateCreating, time.Now().UTC().Round(0)
	if _, err := tx.ExecContext(ctx, "INSERT INTO snapshots ("+snapshotColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		sn.ID, sn.OwnerUID, sn.Label, sn.Source, sn.State, sn.VCPUs, sn.MemoryMiB, sn.DiskGiB,
		string(dns), sn.DataMount, sn.DataGiB, sn.DefaultUser, stamp(sn.CreatedAt), hooks, sn.CreatePending, sn.ContextDigest, sn.BuildSecretsDigest,
		sn.AgentProtocol, sn.DataCreatePending, imageEnv, sn.ImageWorkdir, env, sn.Workdir); err != nil {
		return Snapshot{}, err
	}
	if err := insertSecrets(ctx, tx, "snapshot_secrets", "snapshot_id", sn.ID, secrets); err != nil {
		return Snapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return Snapshot{}, err
	}
	return sn, nil
}

// SetSnapshotState moves snapshot id between "creating" and "ready", or
// returns ErrSnapshotNotFound.
func (s *Store) SetSnapshotState(ctx context.Context, id, state string) error {
	return snapshotNotFound(s.exec(ctx, "UPDATE snapshots SET state = ? WHERE id = ?", state, id))
}

// GetSnapshot returns ownerUID's snapshot labelled label, or
// ErrSnapshotNotFound.
func (s *Store) GetSnapshot(ctx context.Context, ownerUID int, label string) (Snapshot, error) {
	return scanSnapshot(s.db.QueryRowContext(ctx,
		"SELECT "+snapshotColumns+" FROM snapshots WHERE owner_uid = ? AND label = ?", ownerUID, label))
}

// ListSnapshots returns ownerUID's snapshots, or every snapshot when all is
// set, ordered by owner and label.
func (s *Store) ListSnapshots(ctx context.Context, ownerUID int, all bool) ([]Snapshot, error) {
	stmt := "SELECT " + snapshotColumns + " FROM snapshots WHERE owner_uid = ? ORDER BY owner_uid, label"
	args := []any{ownerUID}
	if all {
		stmt, args = "SELECT "+snapshotColumns+" FROM snapshots ORDER BY owner_uid, label", nil
	}
	rows, err := s.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Snapshot
	for rows.Next() {
		sn, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

// SnapshotSecrets returns snapshot id's secrets in name order, an empty
// slice when it has none or does not exist.
func (s *Store) SnapshotSecrets(ctx context.Context, id string) ([]Secret, error) {
	return s.querySecrets(ctx, "snapshot_secrets", "snapshot_id", id)
}

// DeleteSnapshot removes snapshot id and, by cascade, its secrets, or
// returns ErrSnapshotNotFound.
func (s *Store) DeleteSnapshot(ctx context.Context, id string) error {
	return snapshotNotFound(s.exec(ctx, "DELETE FROM snapshots WHERE id = ?", id))
}

// snapshotNotFound maps exec's ErrNotFound to ErrSnapshotNotFound.
func snapshotNotFound(err error) error {
	if errors.Is(err, ErrNotFound) {
		return ErrSnapshotNotFound
	}
	return err
}

// scanSnapshot reads one row of snapshotColumns, mapping sql.ErrNoRows to
// ErrSnapshotNotFound.
func scanSnapshot(r scanner) (Snapshot, error) {
	var sn Snapshot
	var dns, created, hooks, imageEnv, env string
	err := r.Scan(&sn.ID, &sn.OwnerUID, &sn.Label, &sn.Source, &sn.State, &sn.VCPUs, &sn.MemoryMiB, &sn.DiskGiB,
		&dns, &sn.DataMount, &sn.DataGiB, &sn.DefaultUser, &created, &hooks, &sn.CreatePending, &sn.ContextDigest, &sn.BuildSecretsDigest, &sn.AgentProtocol,
		&sn.DataCreatePending, &imageEnv, &sn.ImageWorkdir, &env, &sn.Workdir)
	if errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, ErrSnapshotNotFound
	}
	if err != nil {
		return Snapshot{}, err
	}
	if dns != "" {
		if err := json.Unmarshal([]byte(dns), &sn.DNS); err != nil {
			return Snapshot{}, fmt.Errorf("snapshot %s dns: %w", sn.ID, err)
		}
	}
	if sn.Hooks, err = parseHooks(hooks); err != nil {
		return Snapshot{}, fmt.Errorf("snapshot %s hooks: %w", sn.ID, err)
	}
	if sn.ImageEnv, err = parseList(imageEnv); err != nil {
		return Snapshot{}, fmt.Errorf("snapshot %s image env: %w", sn.ID, err)
	}
	if sn.Env, err = parseMap(env); err != nil {
		return Snapshot{}, fmt.Errorf("snapshot %s env: %w", sn.ID, err)
	}
	sn.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	return sn, err
}
