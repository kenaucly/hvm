// Package store keeps hvmd's workspace records in a SQLite database.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/network"
)

var (
	// ErrNotFound reports that no workspace matches the lookup.
	ErrNotFound = errors.New("workspace not found")
	// ErrExists reports that the owner already has a workspace with that name.
	ErrExists = errors.New("workspace already exists")
	// ErrNoIndex reports that every network index is taken.
	ErrNoIndex = errors.New("no free network index")
	// ErrSnapshotNotFound reports that no snapshot matches the lookup.
	ErrSnapshotNotFound = errors.New("snapshot not found")
	// ErrSnapshotExists reports that the owner already has a snapshot with
	// that label.
	ErrSnapshotExists = errors.New("snapshot already exists")
)

// Workspace states. A suspended workspace has no VM but keeps a snapshot
// on disk that the next start resumes; suspending is the state while the
// snapshot is written. Snapshotting is the state of a running workspace
// while its disks are copied into a labelled snapshot.
const (
	StateStopped      = "stopped"
	StateStarting     = "starting"
	StateRunning      = "running"
	StateStopping     = "stopping"
	StateSuspending   = "suspending"
	StateSuspended    = "suspended"
	StateSnapshotting = "snapshotting"
)

// Snapshot states. A creating snapshot holds its label and its quota while
// its disks are copied; a ready one can be cloned and restored.
const (
	SnapshotStateCreating = "creating"
	SnapshotStateReady    = "ready"
)

// Workspace is one persisted workspace record.
type Workspace struct {
	ID                                       string
	Name                                     string
	OwnerUID                                 int
	Idx                                      int
	State                                    string
	LastError                                string
	VCPUs, MemoryMiB, DiskGiB                int
	DNS                                      []string // stored as a JSON array
	ImageTag, FirecrackerVersion, KernelPath string
	CreatedAt, UpdatedAt                     time.Time // UTC
	DefaultUser                              string    // the image's USER, "" when it sets none
	DataMount                                string    // guest path of the data disk, "" for none
	DataGiB                                  int       // data disk size, 0 for none
	// SnapshotFirecracker and SnapshotKernel record the Firecracker version
	// and host kernel release that took the workspace's snapshot, "" when
	// it has none.
	SnapshotFirecracker, SnapshotKernel string
	Hooks                               api.Hooks // stored as JSON, "" when zero
	// CreatePending says the on_create hook still has to run for this
	// root disk.
	CreatePending bool
	// ContextDigest is the digest of the build context the root disk was
	// built from, "" when not recorded.
	ContextDigest string
	// BuildSecretsDigest is the digest of the values of the secrets the
	// Dockerfile mounted when the root disk was built, "" when not recorded.
	BuildSecretsDigest string
	// SecretsPending says a delivery of the workspace's secrets, or the
	// on_secrets hook after it, has still to succeed; snapshots do not
	// carry it.
	SecretsPending bool
	// AgentProtocol is the wire protocol of the agent baked into the root
	// disk, 0 when not recorded.
	AgentProtocol int
	// DataCreatePending says the on_data_create hook still has to run for
	// this data disk.
	DataCreatePending bool
	// ImageEnv is the image's ENV as KEY=VALUE entries and ImageWorkdir its
	// WORKDIR, recorded at build time; nil and "" when not recorded.
	ImageEnv     []string // stored as a JSON array, "" when empty
	ImageWorkdir string
	// Env and Workdir are the env and workdir keys of hvm.yaml, nil and ""
	// when not set.
	Env     map[string]string // stored as a JSON object, "" when empty
	Workdir string
	// Balloon says the VM was booted with a balloon device, so it can be
	// squeezed; a row that never booted, or last booted before the device
	// existed, has none. Only SetBalloon writes it.
	Balloon bool
}

// SpecUpdate is what a rebuild, resize or restore writes back.
type SpecUpdate struct {
	VCPUs, MemoryMiB, DiskGiB int
	DNS                       []string
	DataMount                 string
	DataGiB                   int
	DefaultUser               string
	Hooks                     api.Hooks
	ContextDigest             string // "" clears the recorded digest
	BuildSecretsDigest        string // "" clears the recorded digest
	ImageEnv                  []string
	ImageWorkdir              string
	Env                       map[string]string
	Workdir                   string
	// AgentProtocol, when not nil, is written to agent_protocol, a pointer
	// to 0 clearing it; nil leaves the column as it is.
	AgentProtocol *int
	// CreatePending, when not nil, is written to create_pending; nil
	// leaves the column as it is.
	CreatePending *bool
	// DataCreatePending, when not nil, is written to data_create_pending;
	// nil leaves the column as it is.
	DataCreatePending *bool
}

// Secret is one stored secret of a workspace. An empty value is stored as
// an empty blob and reads back nil, so callers compare len(Value), not the
// slice itself.
type Secret struct {
	Name   string
	Export bool
	Value  []byte
	// Path, Owner and Mode place the secret as a file in the guest, ""
	// when not declared; Mode is the octal string as declared.
	Path, Owner, Mode string
	// SSHKey marks a secret whose value is an ssh private key to load
	// into the workspace's in-guest ssh agent.
	SSHKey bool
}

// Store is the workspace database.
type Store struct {
	db       *sql.DB
	maxIndex int // largest allocatable network index
}

// insertColumns lists the workspaces columns insert writes, in its order;
// balloon is left to its default, since only a boot records the device.
const insertColumns = `id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
	dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib,
	snapshot_firecracker, snapshot_kernel, hooks, create_pending, context_digest, build_secrets_digest,
	secrets_pending, agent_protocol, data_create_pending, image_env, image_workdir, env, workdir`

// columns lists the workspaces columns in the order scan reads them.
const columns = insertColumns + `, balloon`

// Open opens the database at path, creating it with mode 0600 if needed,
// and migrates it to the current schema.
func Open(path string) (*Store, error) {
	if err := createFile(path); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, maxIndex: network.MaxIndex}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return s, nil
}

// createFile creates path if missing and forces its mode to 0600.
func createFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Chmod(0o600)
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Create inserts w as a new stopped workspace with its secrets in one
// transaction, assigning its ID, the smallest free network index, and its
// timestamps, and returns the stored record.
func (s *Store) Create(ctx context.Context, w Workspace, secrets []Secret) (Workspace, error) {
	id, err := newID()
	if err != nil {
		return Workspace{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE via _txlock
	if err != nil {
		return Workspace{}, err
	}
	defer tx.Rollback()
	if err := checkFree(ctx, tx, w.OwnerUID, w.Name); err != nil {
		return Workspace{}, err
	}
	idx, err := s.freeIndex(ctx, tx)
	if err != nil {
		return Workspace{}, err
	}
	now := time.Now().UTC().Round(0)
	w.ID, w.Idx, w.State, w.LastError, w.CreatedAt, w.UpdatedAt = id, idx, StateStopped, "", now, now
	w.Balloon = false // a new row has not booted
	if err := insert(ctx, tx, w); err != nil {
		return Workspace{}, err
	}
	if err := insertSecrets(ctx, tx, "secrets", "workspace_id", w.ID, secrets); err != nil {
		return Workspace{}, err
	}
	if err := tx.Commit(); err != nil {
		return Workspace{}, err
	}
	return w, nil
}

// newID returns 12 random hex characters.
func newID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// checkFree returns ErrExists if owner already has a workspace called name.
func checkFree(ctx context.Context, tx *sql.Tx, owner int, name string) error {
	var n int
	err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM workspaces WHERE owner_uid = ? AND name = ?", owner, name).Scan(&n)
	if err != nil {
		return err
	}
	if n > 0 {
		return ErrExists
	}
	return nil
}

// freeIndex returns the smallest index in 0..maxIndex not in use.
func (s *Store) freeIndex(ctx context.Context, tx *sql.Tx) (int, error) {
	rows, err := tx.QueryContext(ctx, "SELECT idx FROM workspaces ORDER BY idx")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	next := 0
	for rows.Next() {
		var idx int
		if err := rows.Scan(&idx); err != nil {
			return 0, err
		}
		if idx != next {
			break
		}
		next++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if next > s.maxIndex {
		return 0, ErrNoIndex
	}
	return next, nil
}

// insert writes w as a new row.
func insert(ctx context.Context, tx *sql.Tx, w Workspace) error {
	dns, err := json.Marshal(w.DNS)
	if err != nil {
		return err
	}
	hooks, err := hooksJSON(w.Hooks)
	if err != nil {
		return err
	}
	imageEnv, err := listJSON(w.ImageEnv)
	if err != nil {
		return err
	}
	env, err := mapJSON(w.Env)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO workspaces ("+insertColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		w.ID, w.Name, w.OwnerUID, w.Idx, w.State, w.LastError, w.VCPUs, w.MemoryMiB, w.DiskGiB,
		string(dns), w.ImageTag, w.FirecrackerVersion, w.KernelPath, stamp(w.CreatedAt), stamp(w.UpdatedAt), w.DefaultUser,
		w.DataMount, w.DataGiB, w.SnapshotFirecracker, w.SnapshotKernel, hooks, w.CreatePending, w.ContextDigest, w.BuildSecretsDigest,
		w.SecretsPending, w.AgentProtocol, w.DataCreatePending, imageEnv, w.ImageWorkdir, env, w.Workdir)
	return err
}

// insertSecrets writes secrets as rows of table whose owning row, a
// workspace or a snapshot, is id in column.
func insertSecrets(ctx context.Context, tx *sql.Tx, table, column, id string, secrets []Secret) error {
	for _, sec := range secrets {
		export := 0
		if sec.Export {
			export = 1
		}
		sshKey := 0
		if sec.SSHKey {
			sshKey = 1
		}
		value := sec.Value
		if value == nil {
			value = []byte{}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO "+table+" ("+column+", name, export, value, path, owner, mode, ssh_key) VALUES (?,?,?,?,?,?,?,?)",
			id, sec.Name, export, value, sec.Path, sec.Owner, sec.Mode, sshKey); err != nil {
			return fmt.Errorf("secret %s: %w", sec.Name, err)
		}
	}
	return nil
}

// ReplaceSecrets replaces workspace id's secrets in one transaction and
// bumps updated_at, or returns ErrNotFound.
func (s *Store) ReplaceSecrets(ctx context.Context, id string, secrets []Secret) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "UPDATE workspaces SET updated_at = ? WHERE id = ?", stamp(time.Now()), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM secrets WHERE workspace_id = ?", id); err != nil {
		return err
	}
	if err := insertSecrets(ctx, tx, "secrets", "workspace_id", id, secrets); err != nil {
		return err
	}
	return tx.Commit()
}

// Secrets returns workspace id's secrets in name order, an empty slice when
// it has none or does not exist.
func (s *Store) Secrets(ctx context.Context, id string) ([]Secret, error) {
	return s.querySecrets(ctx, "secrets", "workspace_id", id)
}

// querySecrets returns the rows of table whose column is id in name order,
// an empty slice when there are none.
func (s *Store) querySecrets(ctx context.Context, table, column, id string) ([]Secret, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT name, export, value, path, owner, mode, ssh_key FROM "+table+" WHERE "+column+" = ? ORDER BY name", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Secret{}
	for rows.Next() {
		var sec Secret
		var export, sshKey int
		if err := rows.Scan(&sec.Name, &export, &sec.Value, &sec.Path, &sec.Owner, &sec.Mode, &sshKey); err != nil {
			return nil, err
		}
		sec.Export = export != 0
		sec.SSHKey = sshKey != 0
		out = append(out, sec)
	}
	return out, rows.Err()
}

// Get returns owner's workspace called name, or ErrNotFound.
func (s *Store) Get(ctx context.Context, ownerUID int, name string) (Workspace, error) {
	return scan(s.db.QueryRowContext(ctx,
		"SELECT "+columns+" FROM workspaces WHERE owner_uid = ? AND name = ?", ownerUID, name))
}

// GetByID returns the workspace with id, or ErrNotFound.
func (s *Store) GetByID(ctx context.Context, id string) (Workspace, error) {
	return scan(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM workspaces WHERE id = ?", id))
}

// List returns ownerUID's workspaces, or every workspace when all is set,
// ordered by owner and name.
func (s *Store) List(ctx context.Context, ownerUID int, all bool) ([]Workspace, error) {
	if all {
		return s.query(ctx, "SELECT "+columns+" FROM workspaces ORDER BY owner_uid, name")
	}
	return s.query(ctx, "SELECT "+columns+" FROM workspaces WHERE owner_uid = ? ORDER BY owner_uid, name", ownerUID)
}

// NotStopped returns every workspace whose state is not stopped, ordered by
// owner and name. Suspended, suspending and snapshotting rows are among them,
// so they reach the manager's Reconcile.
func (s *Store) NotStopped(ctx context.Context) ([]Workspace, error) {
	return s.query(ctx, "SELECT "+columns+" FROM workspaces WHERE state != ? ORDER BY owner_uid, name", StateStopped)
}

// SetState records the workspace's state and last error and bumps its
// updated_at, or returns ErrNotFound.
func (s *Store) SetState(ctx context.Context, id, state, lastError string) error {
	return s.exec(ctx, "UPDATE workspaces SET state = ?, last_error = ?, updated_at = ? WHERE id = ?",
		state, lastError, stamp(time.Now()), id)
}

// SetDefaultUser records the workspace's default login user and bumps its
// updated_at, or returns ErrNotFound.
func (s *Store) SetDefaultUser(ctx context.Context, id, user string) error {
	return s.exec(ctx, "UPDATE workspaces SET default_user = ?, updated_at = ? WHERE id = ?",
		user, stamp(time.Now()), id)
}

// SetSnapshot records the Firecracker version and host kernel release that
// took the workspace's snapshot, "" for both when it has none, and bumps its
// updated_at, or returns ErrNotFound.
func (s *Store) SetSnapshot(ctx context.Context, id, firecracker, kernel string) error {
	return s.exec(ctx, "UPDATE workspaces SET snapshot_firecracker = ?, snapshot_kernel = ?, updated_at = ? WHERE id = ?",
		firecracker, kernel, stamp(time.Now()), id)
}

// SetCreatePending records whether the on_create hook still has to run for
// the workspace's root disk and bumps its updated_at, or returns ErrNotFound.
func (s *Store) SetCreatePending(ctx context.Context, id string, pending bool) error {
	return s.exec(ctx, "UPDATE workspaces SET create_pending = ?, updated_at = ? WHERE id = ?",
		pending, stamp(time.Now()), id)
}

// SetDataCreatePending records whether the on_data_create hook still has to
// run for the workspace's data disk and bumps its updated_at, or returns
// ErrNotFound.
func (s *Store) SetDataCreatePending(ctx context.Context, id string, pending bool) error {
	return s.exec(ctx, "UPDATE workspaces SET data_create_pending = ?, updated_at = ? WHERE id = ?",
		pending, stamp(time.Now()), id)
}

// SetBalloon records whether the workspace's VM was booted with a balloon
// device and bumps its updated_at, or returns ErrNotFound.
func (s *Store) SetBalloon(ctx context.Context, id string, balloon bool) error {
	return s.exec(ctx, "UPDATE workspaces SET balloon = ?, updated_at = ? WHERE id = ?",
		balloon, stamp(time.Now()), id)
}

// SetSecretsPending records whether a delivery of the workspace's secrets,
// or the on_secrets hook after it, has still to succeed and bumps its
// updated_at, or returns ErrNotFound.
func (s *Store) SetSecretsPending(ctx context.Context, id string, pending bool) error {
	return s.exec(ctx, "UPDATE workspaces SET secrets_pending = ?, updated_at = ? WHERE id = ?",
		pending, stamp(time.Now()), id)
}

// SetAgentProtocol records the wire protocol of the agent in the
// workspace's root disk and bumps its updated_at, or returns ErrNotFound.
func (s *Store) SetAgentProtocol(ctx context.Context, id string, protocol int) error {
	return s.exec(ctx, "UPDATE workspaces SET agent_protocol = ?, updated_at = ? WHERE id = ?",
		protocol, stamp(time.Now()), id)
}

// UpdateSpec writes u to workspace id, its context and build-secrets
// digests, the image's env and workdir and the spec's env and workdir
// included, and bumps its updated_at, or returns ErrNotFound. It writes
// agent_protocol, create_pending and data_create_pending when
// u.AgentProtocol, u.CreatePending and u.DataCreatePending are not nil and
// leaves each alone otherwise.
func (s *Store) UpdateSpec(ctx context.Context, id string, u SpecUpdate) error {
	dns, err := json.Marshal(u.DNS)
	if err != nil {
		return err
	}
	hooks, err := hooksJSON(u.Hooks)
	if err != nil {
		return err
	}
	imageEnv, err := listJSON(u.ImageEnv)
	if err != nil {
		return err
	}
	env, err := mapJSON(u.Env)
	if err != nil {
		return err
	}
	return s.exec(ctx, `UPDATE workspaces SET vcpus = ?, memory_mib = ?, disk_gib = ?, dns = ?,
		data_mount = ?, data_gib = ?, default_user = ?, hooks = ?, context_digest = ?, build_secrets_digest = ?,
		agent_protocol = COALESCE(?, agent_protocol), image_env = ?, image_workdir = ?, env = ?, workdir = ?,
		create_pending = COALESCE(?, create_pending), data_create_pending = COALESCE(?, data_create_pending),
		updated_at = ? WHERE id = ?`,
		u.VCPUs, u.MemoryMiB, u.DiskGiB, string(dns), u.DataMount, u.DataGiB, u.DefaultUser, hooks, u.ContextDigest, u.BuildSecretsDigest,
		u.AgentProtocol, imageEnv, u.ImageWorkdir, env, u.Workdir,
		u.CreatePending, u.DataCreatePending, stamp(time.Now()), id)
}

// Delete removes the workspace with id, or returns ErrNotFound.
func (s *Store) Delete(ctx context.Context, id string) error {
	return s.exec(ctx, "DELETE FROM workspaces WHERE id = ?", id)
}

// exec runs a single-row write and returns ErrNotFound if it touched no row.
func (s *Store) exec(ctx context.Context, stmt string, args ...any) error {
	res, err := s.db.ExecContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// query runs a multi-row select of columns.
func (s *Store) query(ctx context.Context, stmt string, args ...any) ([]Workspace, error) {
	rows, err := s.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		w, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// scanner is a *sql.Row or *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

// scan reads one row of columns, mapping sql.ErrNoRows to ErrNotFound.
func scan(r scanner) (Workspace, error) {
	var w Workspace
	var dns sql.NullString
	var created, updated, hooks, imageEnv, env string
	err := r.Scan(&w.ID, &w.Name, &w.OwnerUID, &w.Idx, &w.State, &w.LastError, &w.VCPUs, &w.MemoryMiB, &w.DiskGiB,
		&dns, &w.ImageTag, &w.FirecrackerVersion, &w.KernelPath, &created, &updated, &w.DefaultUser,
		&w.DataMount, &w.DataGiB, &w.SnapshotFirecracker, &w.SnapshotKernel, &hooks, &w.CreatePending, &w.ContextDigest, &w.BuildSecretsDigest,
		&w.SecretsPending, &w.AgentProtocol, &w.DataCreatePending, &imageEnv, &w.ImageWorkdir, &env, &w.Workdir, &w.Balloon)
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, ErrNotFound
	}
	if err != nil {
		return Workspace{}, err
	}
	if dns.String != "" {
		if err := json.Unmarshal([]byte(dns.String), &w.DNS); err != nil {
			return Workspace{}, fmt.Errorf("workspace %s dns: %w", w.ID, err)
		}
	}
	if w.Hooks, err = parseHooks(hooks); err != nil {
		return Workspace{}, fmt.Errorf("workspace %s hooks: %w", w.ID, err)
	}
	if w.ImageEnv, err = parseList(imageEnv); err != nil {
		return Workspace{}, fmt.Errorf("workspace %s image env: %w", w.ID, err)
	}
	if w.Env, err = parseMap(env); err != nil {
		return Workspace{}, fmt.Errorf("workspace %s env: %w", w.ID, err)
	}
	if w.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return Workspace{}, err
	}
	w.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	return w, err
}

// stamp formats t as UTC RFC 3339 with nanoseconds.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// hooksJSON returns the stored form of h: its JSON, or "" when h is zero.
func hooksJSON(h api.Hooks) (string, error) {
	if h.IsZero() {
		return "", nil
	}
	b, err := json.Marshal(h)
	return string(b), err
}

// parseHooks reads the stored form of hooks back, the zero value for "".
func parseHooks(s string) (api.Hooks, error) {
	var h api.Hooks
	if s == "" {
		return h, nil
	}
	err := json.Unmarshal([]byte(s), &h)
	return h, err
}

// listJSON returns the stored form of l: its JSON, or "" when l is empty.
func listJSON(l []string) (string, error) {
	if len(l) == 0 {
		return "", nil
	}
	b, err := json.Marshal(l)
	return string(b), err
}

// parseList reads the stored form of a list back, nil for "".
func parseList(s string) ([]string, error) {
	if s == "" {
		return nil, nil
	}
	var l []string
	err := json.Unmarshal([]byte(s), &l)
	return l, err
}

// mapJSON returns the stored form of m: its JSON, or "" when m is empty.
func mapJSON(m map[string]string) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

// parseMap reads the stored form of a map back, nil for "".
func parseMap(s string) (map[string]string, error) {
	if s == "" {
		return nil, nil
	}
	var m map[string]string
	err := json.Unmarshal([]byte(s), &m)
	return m, err
}
