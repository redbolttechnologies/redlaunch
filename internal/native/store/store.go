// Package store persists Redlaunch Native state in SQLite.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"redlaunch/internal/oauth/oauthstore"
)

// Store is the Redlaunch Native database.
type Store struct {
	*oauthstore.Store
	db *sql.DB
}

// migrations are applied in order. Never change an entry after a release;
// append a new one instead.
var migrations = []string{
	`CREATE TABLE users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		email TEXT NOT NULL UNIQUE,
		password_hash TEXT NOT NULL,
		credential_version INTEGER NOT NULL DEFAULT 1,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE TABLE components (
		name TEXT PRIMARY KEY,
		state TEXT NOT NULL CHECK (state IN ('installing', 'installed')),
		updated_at TEXT NOT NULL
	);
	CREATE TABLE panel_domain (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		name TEXT NOT NULL
	);`,
	`CREATE TABLE runtimes (
		runtime TEXT NOT NULL,
		line TEXT NOT NULL,
		version TEXT NOT NULL,
		source TEXT NOT NULL,
		previous_version TEXT NOT NULL DEFAULT '',
		previous_source TEXT NOT NULL DEFAULT '',
		is_default INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0, 1)),
		changed_at TEXT NOT NULL,
		PRIMARY KEY (runtime, line)
	);
	CREATE UNIQUE INDEX runtimes_one_default ON runtimes (runtime) WHERE is_default = 1;
	CREATE TABLE runtime_catalogs (
		runtime TEXT PRIMARY KEY,
		lines TEXT NOT NULL,
		checked_at TEXT NOT NULL,
		attempted_at TEXT NOT NULL,
		error TEXT NOT NULL
	);`,
	`CREATE TABLE applications (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		type TEXT NOT NULL CHECK (type IN ('service', 'static')),
		command TEXT NOT NULL,
		runtime TEXT,
		line TEXT,
		port INTEGER NOT NULL UNIQUE,
		fallback INTEGER NOT NULL DEFAULT 0 CHECK (fallback IN (0, 1)),
		created_at TEXT NOT NULL,
		changed_at TEXT NOT NULL,
		FOREIGN KEY (runtime, line) REFERENCES runtimes (runtime, line)
	);`,
	`CREATE TABLE routes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		application_id INTEGER NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
		host TEXT NOT NULL,
		path TEXT NOT NULL,
		service_path TEXT NOT NULL,
		UNIQUE (host, path)
	);
	CREATE INDEX routes_by_application ON routes (application_id);
	CREATE TABLE proxy_settings (
		application_id INTEGER UNIQUE REFERENCES applications (id) ON DELETE CASCADE,
		settings TEXT NOT NULL
	);
	-- The row without an application holds the server's defaults.
	CREATE UNIQUE INDEX proxy_settings_default ON proxy_settings (application_id IS NULL) WHERE application_id IS NULL;`,
	`CREATE TABLE ssh_keys (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		application_id INTEGER NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		public_key TEXT NOT NULL,
		fingerprint TEXT NOT NULL,
		created_at TEXT NOT NULL
	);
	CREATE TABLE api_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		display_name TEXT NOT NULL,
		prefix TEXT NOT NULL,
		token_hash BLOB NOT NULL UNIQUE,
		application_id INTEGER REFERENCES applications (id) ON DELETE CASCADE,
		scope TEXT NOT NULL,
		created_at TEXT NOT NULL,
		expires_at TEXT,
		last_used_at TEXT,
		-- Only a server-wide token has no application.
		CHECK ((scope = 'manage') = (application_id IS NULL))
	);`,
	`CREATE TABLE database_engines (
		provider TEXT PRIMARY KEY CHECK (provider IN ('postgres', 'mariadb', 'mysql')),
		major TEXT NOT NULL,
		state TEXT NOT NULL CHECK (state IN ('installing', 'installed')),
		-- Package versions; available is empty until the first check.
		version TEXT NOT NULL,
		available TEXT NOT NULL,
		checked_at TEXT NOT NULL
	);
	-- The packages of MariaDB and MySQL conflict with each other.
	CREATE UNIQUE INDEX database_engines_one_mysql ON database_engines (provider IN ('mariadb', 'mysql')) WHERE provider IN ('mariadb', 'mysql');
	CREATE TABLE database_users (
		username TEXT PRIMARY KEY,
		provider TEXT NOT NULL REFERENCES database_engines (provider) ON DELETE CASCADE,
		created_at TEXT NOT NULL
	);
	CREATE TABLE databases (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		owner TEXT NOT NULL REFERENCES database_users (username),
		provider TEXT NOT NULL REFERENCES database_engines (provider),
		created_at TEXT NOT NULL
	);
	CREATE TABLE database_grants (
		database_id INTEGER NOT NULL REFERENCES databases (id) ON DELETE CASCADE,
		username TEXT NOT NULL REFERENCES database_users (username) ON DELETE CASCADE,
		PRIMARY KEY (database_id, username)
	);
	CREATE TABLE backup_schedules (
		database_id INTEGER PRIMARY KEY REFERENCES databases (id) ON DELETE CASCADE,
		enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
		type TEXT NOT NULL,
		hour INTEGER NOT NULL,
		minute INTEGER NOT NULL,
		weekday TEXT NOT NULL,
		retention_days INTEGER NOT NULL,
		last_at TEXT NOT NULL DEFAULT '',
		last_status TEXT NOT NULL DEFAULT '',
		last_size INTEGER NOT NULL DEFAULT 0
	);`,
	// SQLite cannot change the check that a scope has to pass.
	`CREATE TABLE new_api_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		display_name TEXT NOT NULL,
		prefix TEXT NOT NULL,
		token_hash BLOB NOT NULL UNIQUE,
		application_id INTEGER REFERENCES applications (id) ON DELETE CASCADE,
		scope TEXT NOT NULL,
		created_at TEXT NOT NULL,
		expires_at TEXT,
		last_used_at TEXT,
		-- Only a server-wide token has no application.
		CHECK ((scope IN ('manage', 'read')) = (application_id IS NULL))
	);
	INSERT INTO new_api_tokens SELECT id, display_name, prefix, token_hash, application_id, scope, created_at, expires_at, last_used_at FROM api_tokens;
	DROP TABLE api_tokens;
	ALTER TABLE new_api_tokens RENAME TO api_tokens;
	CREATE TABLE oauth_clients (
		client_id TEXT PRIMARY KEY,
		display_name TEXT NOT NULL,
		redirect_uris TEXT NOT NULL,
		created_at TEXT NOT NULL
	);
	CREATE TABLE oauth_grants (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		client_id TEXT NOT NULL REFERENCES oauth_clients (client_id) ON DELETE CASCADE,
		display_name TEXT NOT NULL,
		resource TEXT NOT NULL,
		scope TEXT NOT NULL CHECK (scope IN ('manage', 'read')),
		-- Always empty. The shared queries use it for Redlaunch.
		application_id INTEGER CHECK (application_id IS NULL),
		access_token_id INTEGER NOT NULL UNIQUE REFERENCES api_tokens (id) ON DELETE CASCADE,
		refresh_token_hash BLOB NOT NULL UNIQUE,
		previous_refresh_token_hash BLOB,
		rotated_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		refresh_idle_expires_at TEXT NOT NULL,
		absolute_expires_at TEXT NOT NULL
	);
	CREATE INDEX oauth_grants_by_client ON oauth_grants (client_id);
	CREATE TABLE oauth_superseded_refresh_tokens (
		refresh_token_hash BLOB PRIMARY KEY,
		grant_id INTEGER NOT NULL REFERENCES oauth_grants (id) ON DELETE CASCADE,
		superseded_at TEXT NOT NULL
	);
	CREATE INDEX oauth_superseded_by_grant ON oauth_superseded_refresh_tokens (grant_id);`,
	// Tokens that already exist may still only restart.
	`ALTER TABLE api_tokens ADD COLUMN can_deploy INTEGER NOT NULL DEFAULT 0 CHECK (can_deploy IN (0, 1));`,
}

// Open opens the database, creating and migrating it when necessary.
func Open(ctx context.Context, path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	// Create the file privately before SQLite opens it, so its sidecar files
	// inherit the same permissions.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("prepare database file: %w", err)
	}
	if err := errors.Join(file.Chmod(0o600), file.Close()); err != nil {
		return nil, fmt.Errorf("protect database file: %w", err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	store := &Store{Store: oauthstore.New(db, insertToken), db: db}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// Snapshot writes a consistent private copy of the database to a new file.
func (s *Store) Snapshot(ctx context.Context, destination string) error {
	// SQLite accepts an existing empty file and keeps its permissions.
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create snapshot: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("create snapshot: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, destination); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this program supports (%d)", version, len(migrations))
	}
	for ; version < len(migrations); version++ {
		if _, err := tx.ExecContext(ctx, migrations[version]); err != nil {
			return fmt.Errorf("apply migration %d: %w", version+1, err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}
	return tx.Commit()
}

func (s *Store) transaction(ctx context.Context, change func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func timestamp() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
