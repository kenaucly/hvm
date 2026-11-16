package store

import (
	"context"
	"database/sql"
	"fmt"
)

// migrations are applied in order; migration i (0-based) brings the database
// to schema version i+1. Append new migrations, never edit applied ones.
var migrations = []string{
	`CREATE TABLE schema_version (version INTEGER NOT NULL);
CREATE TABLE workspaces (
    id TEXT PRIMARY KEY, name TEXT NOT NULL, owner_uid INTEGER NOT NULL,
    idx INTEGER NOT NULL UNIQUE, state TEXT NOT NULL, last_error TEXT NOT NULL DEFAULT '',
    vcpus INTEGER NOT NULL, memory_mib INTEGER NOT NULL, disk_gib INTEGER NOT NULL,
    dns TEXT NOT NULL, image_tag TEXT NOT NULL, firecracker_version TEXT NOT NULL,
    kernel_path TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
    UNIQUE (owner_uid, name));`,
	`ALTER TABLE workspaces ADD COLUMN default_user TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE workspaces ADD COLUMN data_mount TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN data_gib INTEGER NOT NULL DEFAULT 0;`,
	`CREATE TABLE secrets (workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE, name TEXT NOT NULL, export INTEGER NOT NULL, value BLOB NOT NULL, PRIMARY KEY (workspace_id, name));`,
	`ALTER TABLE workspaces ADD COLUMN snapshot_firecracker TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN snapshot_kernel TEXT NOT NULL DEFAULT '';`,
	`CREATE TABLE snapshots (
    id TEXT PRIMARY KEY, owner_uid INTEGER NOT NULL, label TEXT NOT NULL,
    source TEXT NOT NULL, state TEXT NOT NULL,
    vcpus INTEGER NOT NULL, memory_mib INTEGER NOT NULL, disk_gib INTEGER NOT NULL,
    dns TEXT NOT NULL, data_mount TEXT NOT NULL, data_gib INTEGER NOT NULL,
    default_user TEXT NOT NULL, created_at TEXT NOT NULL,
    UNIQUE (owner_uid, label));
CREATE TABLE snapshot_secrets (
    snapshot_id TEXT NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
    name TEXT NOT NULL, export INTEGER NOT NULL, value BLOB NOT NULL,
    PRIMARY KEY (snapshot_id, name));`,
	`ALTER TABLE workspaces ADD COLUMN hooks TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN create_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE snapshots ADD COLUMN hooks TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN create_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE secrets ADD COLUMN path TEXT NOT NULL DEFAULT '';
ALTER TABLE secrets ADD COLUMN owner TEXT NOT NULL DEFAULT '';
ALTER TABLE secrets ADD COLUMN mode TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshot_secrets ADD COLUMN path TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshot_secrets ADD COLUMN owner TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshot_secrets ADD COLUMN mode TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE workspaces ADD COLUMN context_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN context_digest TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE workspaces ADD COLUMN build_secrets_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN build_secrets_digest TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE secrets ADD COLUMN ssh_key INTEGER NOT NULL DEFAULT 0;
ALTER TABLE snapshot_secrets ADD COLUMN ssh_key INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE workspaces ADD COLUMN secrets_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workspaces ADD COLUMN agent_protocol INTEGER NOT NULL DEFAULT 0;
ALTER TABLE snapshots ADD COLUMN agent_protocol INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE workspaces ADD COLUMN data_create_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workspaces ADD COLUMN image_env TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN image_workdir TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN env TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN workdir TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN data_create_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE snapshots ADD COLUMN image_env TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN image_workdir TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN env TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN workdir TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE workspaces ADD COLUMN balloon INTEGER NOT NULL DEFAULT 0;`,
}

// migrate applies every migration newer than the database's schema version,
// each in its own transaction.
func (s *Store) migrate(ctx context.Context) error {
	v, err := s.schemaVersion(ctx)
	if err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than supported %d", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		if err := s.apply(ctx, i+1, migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	return nil
}

// apply runs one migration and records version in a single transaction.
func (s *Store) apply(ctx context.Context, version int, stmt string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM schema_version"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO schema_version (version) VALUES (?)", version); err != nil {
		return err
	}
	return tx.Commit()
}

// schemaVersion returns the applied schema version, 0 for an empty database.
func (s *Store) schemaVersion(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_version'").Scan(&n)
	if err != nil || n == 0 {
		return 0, err
	}
	var v int
	err = s.db.QueryRowContext(ctx, "SELECT version FROM schema_version").Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return v, err
}
