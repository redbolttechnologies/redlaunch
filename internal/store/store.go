// Package store implements SQLite persistence for application metadata.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"
	"redlaunch/internal/application"
	"redlaunch/internal/oauth/oauthstore"
)

// ErrNotFound is kept as a store-level alias for callers that already use the
// persistence package while allowing higher layers to depend on the domain
// error instead.
var ErrNotFound = application.ErrNotFound

// Store is the SQLite-backed application repository.
type Store struct {
	*oauthstore.Store
	db *sql.DB
}

// Open opens a SQLite database, applies pending migrations, and serializes
// access through one connection to keep the small application write-friendly.
func Open(ctx context.Context, databasePath string) (*Store, error) {
	if strings.TrimSpace(databasePath) == "" {
		return nil, errors.New("database path is required")
	}

	databasePath, err := filepath.Abs(databasePath)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := ensureParent(databasePath); err != nil {
		return nil, err
	}

	// Create privately before SQLite opens the file so WAL/SHM sidecars inherit
	// the same permissions. Existing databases now contain password hashes too.
	file, err := os.OpenFile(databasePath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("prepare database file: %w", err)
	}
	permissionErr := file.Chmod(0o600)
	closeErr := file.Close()
	if permissionErr != nil {
		return nil, fmt.Errorf("protect database file: %w", permissionErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close database file: %w", closeErr)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(databasePath+suffix, 0o600); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("protect database sidecar: %w", err)
		}
	}

	dsn := "file:" + filepath.ToSlash(databasePath) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	store := &Store{Store: oauthstore.New(db, insertAPIToken), db: db}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}
	return store, nil
}

func ensureParent(databasePath string) error {
	if err := os.MkdirAll(filepath.Dir(databasePath), 0o750); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	return nil
}

// Close releases the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// AddAuthorizedEmail adds one normalized email address to the login
// allowlist. The table stores no authentication secrets.
func (s *Store) AddAuthorizedEmail(ctx context.Context, email string) error {
	email, err := application.ValidateEmail(email)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO users (email, created_at, updated_at)
		VALUES (?, ?, ?)`, email, time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		if isUniqueConstraint(err) {
			return application.ErrAuthorizedEmailAlreadyExists
		}
		return fmt.Errorf("add authorized email: %w", err)
	}
	return nil
}

// IsAuthorizedEmail reports whether an email address is in the login
// allowlist.
func (s *Store) IsAuthorizedEmail(ctx context.Context, email string) (bool, error) {
	email, err := application.ValidateEmail(email)
	if err != nil {
		return false, err
	}
	var exists int
	err = s.db.QueryRowContext(ctx, `
		SELECT 1
		FROM users
		WHERE email = ?
		LIMIT 1`, email).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check authorized email: %w", err)
	}
	return exists == 1, nil
}

// ListAuthorizedEmails returns the login allowlist in stable alphabetical
// order. It is primarily useful to administrative tooling and tests.
func (s *Store) ListAuthorizedEmails(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT email
		FROM users
		WHERE email IS NOT NULL
		ORDER BY email ASC`)
	if err != nil {
		return nil, fmt.Errorf("list authorized emails: %w", err)
	}
	defer rows.Close()

	var emails []string
	for rows.Next() {
		var email string
		if err := rows.Scan(&email); err != nil {
			return nil, fmt.Errorf("scan authorized email: %w", err)
		}
		emails = append(emails, email)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate authorized emails: %w", err)
	}
	return emails, nil
}

// ListRedlaunchDomains returns the hostnames that publish the Redlaunch
// management interface in creation order. Every stored domain is live.
func (s *Store) ListRedlaunchDomains(ctx context.Context) ([]application.RedlaunchDomain, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name
		FROM redlaunch_domains
		ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list Redlaunch domains: %w", err)
	}
	defer rows.Close()

	var domains []application.RedlaunchDomain
	for rows.Next() {
		var item application.RedlaunchDomain
		if err := rows.Scan(&item.ID, &item.Name); err != nil {
			return nil, fmt.Errorf("scan Redlaunch domain: %w", err)
		}
		domains = append(domains, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Redlaunch domains: %w", err)
	}
	return domains, nil
}

// CreateRedlaunchDomain persists one hostname for the Redlaunch management
// interface.
func (s *Store) CreateRedlaunchDomain(ctx context.Context, item application.RedlaunchDomain) (application.RedlaunchDomain, error) {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO redlaunch_domains (name)
		VALUES (?)`, item.Name)
	if err != nil {
		if isUniqueConstraint(err) {
			return application.RedlaunchDomain{}, application.ErrDomainAlreadyExists
		}
		return application.RedlaunchDomain{}, fmt.Errorf("create Redlaunch domain: %w", err)
	}
	item.ID, err = result.LastInsertId()
	if err != nil {
		return application.RedlaunchDomain{}, fmt.Errorf("read Redlaunch domain ID: %w", err)
	}
	return item, nil
}

// DeleteRedlaunchDomain removes one hostname from the Redlaunch management
// interface.
func (s *Store) DeleteRedlaunchDomain(ctx context.Context, name string) error {
	result, err := s.db.ExecContext(ctx, `
		DELETE FROM redlaunch_domains
		WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("delete Redlaunch domain: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read deleted Redlaunch domain count: %w", err)
	}
	if affected == 0 {
		return application.ErrDomainNotFound
	}
	return nil
}

// List returns applications in creation order.
func (s *Store) List(ctx context.Context) ([]application.Application, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, folder_name, created_at,
			(SELECT COUNT(*) FROM services WHERE application_id = applications.id)
		FROM applications
		ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list applications: %w", err)
	}
	defer rows.Close()

	var applications []application.Application
	for rows.Next() {
		var item application.Application
		var createdAt string
		if err := rows.Scan(&item.ID, &item.Name, &item.FolderName, &createdAt, &item.ServiceCount); err != nil {
			return nil, fmt.Errorf("scan application: %w", err)
		}
		item.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse application timestamp: %w", err)
		}
		applications = append(applications, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate applications: %w", err)
	}
	return applications, nil
}

// ListApplications is an explicit alias for callers that prefer repository
// methods named after the resource.
func (s *Store) ListApplications(ctx context.Context) ([]application.Application, error) {
	return s.List(ctx)
}

// Get returns one application by its database ID.
func (s *Store) Get(ctx context.Context, id int64) (application.Application, error) {
	var item application.Application
	var createdAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, folder_name, created_at,
			(SELECT COUNT(*) FROM services WHERE application_id = applications.id)
		FROM applications
		WHERE id = ?`, id).Scan(&item.ID, &item.Name, &item.FolderName, &createdAt, &item.ServiceCount)
	if errors.Is(err, sql.ErrNoRows) {
		return application.Application{}, ErrNotFound
	}
	if err != nil {
		return application.Application{}, fmt.Errorf("get application: %w", err)
	}
	item.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return application.Application{}, fmt.Errorf("parse application timestamp: %w", err)
	}
	return item, nil
}

// ListServices returns an application's service metadata in creation order.
func (s *Store) ListServices(ctx context.Context, applicationID int64) ([]application.Service, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, application_id, name, service_type, image_name, postgres_version, database_name, database_user,
			redis_version, redis_port, redis_persist_to_disk, created_at
		FROM services
		WHERE application_id = ?
		ORDER BY id ASC`, applicationID)
	if err != nil {
		return nil, fmt.Errorf("list application services: %w", err)
	}
	defer rows.Close()

	var services []application.Service
	for rows.Next() {
		var item application.Service
		var createdAt string
		var redisPersistToDisk int
		if err := rows.Scan(
			&item.ID,
			&item.ApplicationID,
			&item.Name,
			&item.Type,
			&item.ImageName,
			&item.PostgresVersion,
			&item.DatabaseName,
			&item.DatabaseUser,
			&item.RedisVersion,
			&item.RedisPort,
			&redisPersistToDisk,
			&createdAt,
		); err != nil {
			return nil, fmt.Errorf("scan application service: %w", err)
		}
		item.RedisPersistToDisk = redisPersistToDisk != 0
		item.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse application service timestamp: %w", err)
		}
		services = append(services, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate application services: %w", err)
	}
	return services, nil
}

// GetBackupSchedule returns the schedule stored for one service.
func (s *Store) GetBackupSchedule(ctx context.Context, serviceID int64) (application.BackupSchedule, error) {
	var schedule application.BackupSchedule
	var enabled int
	var lastBackupAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT service_id, enabled, schedule_type, hour, minute, weekday,
			retention_days, backup_location, last_backup_at, last_backup_status,
			last_backup_size
		FROM backup_schedules
		WHERE service_id = ?`, serviceID).Scan(
		&schedule.ServiceID,
		&enabled,
		&schedule.ScheduleType,
		&schedule.Hour,
		&schedule.Minute,
		&schedule.Weekday,
		&schedule.RetentionDays,
		&schedule.BackupLocation,
		&lastBackupAt,
		&schedule.LastBackupStatus,
		&schedule.LastBackupSize,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return application.BackupSchedule{}, application.ErrBackupScheduleNotFound
	}
	if err != nil {
		return application.BackupSchedule{}, fmt.Errorf("get backup schedule: %w", err)
	}
	schedule.Enabled = enabled != 0
	if lastBackupAt != "" {
		schedule.LastBackupAt, err = time.Parse(time.RFC3339Nano, lastBackupAt)
		if err != nil {
			return application.BackupSchedule{}, fmt.Errorf("parse backup timestamp: %w", err)
		}
	}
	return schedule, nil
}

// SaveBackupSchedule creates or updates one service's backup schedule.
func (s *Store) SaveBackupSchedule(ctx context.Context, schedule application.BackupSchedule) error {
	enabled := 0
	if schedule.Enabled {
		enabled = 1
	}
	lastBackupAt := ""
	if !schedule.LastBackupAt.IsZero() {
		lastBackupAt = schedule.LastBackupAt.Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_schedules (
			service_id, enabled, schedule_type, hour, minute, weekday,
			retention_days, backup_location, last_backup_at, last_backup_status,
			last_backup_size
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(service_id) DO UPDATE SET
			enabled = excluded.enabled,
			schedule_type = excluded.schedule_type,
			hour = excluded.hour,
			minute = excluded.minute,
			weekday = excluded.weekday,
			retention_days = excluded.retention_days,
			backup_location = excluded.backup_location,
			last_backup_at = excluded.last_backup_at,
			last_backup_status = excluded.last_backup_status,
			last_backup_size = excluded.last_backup_size`,
		schedule.ServiceID,
		enabled,
		schedule.ScheduleType,
		schedule.Hour,
		schedule.Minute,
		schedule.Weekday,
		schedule.RetentionDays,
		schedule.BackupLocation,
		lastBackupAt,
		schedule.LastBackupStatus,
		schedule.LastBackupSize,
	)
	if err != nil {
		return fmt.Errorf("save backup schedule: %w", err)
	}
	return nil
}

// UpdateBackupStatus changes only completion metadata. Keeping schedule
// fields out of this statement prevents a backup that started with an older
// schedule snapshot from reverting a concurrent schedule edit.
func (s *Store) UpdateBackupStatus(ctx context.Context, serviceID int64, at time.Time, status string, sizeBytes int64) error {
	lastBackupAt := ""
	if !at.IsZero() {
		lastBackupAt = at.UTC().Format(time.RFC3339Nano)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE backup_schedules
		SET last_backup_at = ?, last_backup_status = ?, last_backup_size = ?
		WHERE service_id = ?`, lastBackupAt, status, sizeBytes, serviceID)
	if err != nil {
		return fmt.Errorf("update backup status: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read updated backup status count: %w", err)
	}
	if affected == 0 {
		return application.ErrBackupScheduleNotFound
	}
	return nil
}

// AcquireBackupLease reserves one service for a backup, restore, retention,
// or deletion operation. Expired rows are reclaimed inside the same write
// transaction, so a crashed process cannot hold the service forever.
func (s *Store) AcquireBackupLease(ctx context.Context, serviceID int64, operation, token string, now, expiresAt time.Time) error {
	if serviceID < 1 || strings.TrimSpace(operation) == "" || strings.TrimSpace(token) == "" {
		return errors.New("backup lease arguments are invalid")
	}
	nowText := strconv.FormatInt(now.UTC().UnixNano(), 10)
	expiresText := strconv.FormatInt(expiresAt.UTC().UnixNano(), 10)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin backup lease: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM backup_leases
		WHERE service_id = ? AND CAST(expires_at AS INTEGER) <= CAST(? AS INTEGER)`, serviceID, nowText); err != nil {
		return fmt.Errorf("reclaim expired backup lease: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO backup_leases (service_id, operation, token, acquired_at, expires_at)
		VALUES (?, ?, ?, ?, ?)`, serviceID, operation, token, nowText, expiresText); err != nil {
		if isUniqueConstraint(err) {
			return application.ErrBackupOperationInProgress
		}
		return fmt.Errorf("acquire backup lease: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit backup lease: %w", err)
	}
	return nil
}

// ReleaseBackupLease releases only the lease identified by the caller's
// token. Release is idempotent so bounded cleanup can safely call it after a
// cancellation or an expired lease.
func (s *Store) ReleaseBackupLease(ctx context.Context, serviceID int64, token string) error {
	if serviceID < 1 || strings.TrimSpace(token) == "" {
		return errors.New("backup lease arguments are invalid")
	}
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM backup_leases
		WHERE service_id = ? AND token = ?`, serviceID, token); err != nil {
		return fmt.Errorf("release backup lease: %w", err)
	}
	return nil
}

// GetRegistryRetentionKeep returns the global keep count shared by automatic
// registry retention and manual purge. Zero means unlimited. Missing or
// invalid values fall back to the application default.
func (s *Store) GetRegistryRetentionKeep(ctx context.Context) (int, error) {
	var keep int
	err := s.db.QueryRowContext(ctx, `SELECT registry_retention_keep FROM redlaunch_settings WHERE id = 1`).Scan(&keep)
	if errors.Is(err, sql.ErrNoRows) {
		return application.DefaultRegistryRetentionKeep, nil
	}
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such column") {
			return application.DefaultRegistryRetentionKeep, nil
		}
		return 0, fmt.Errorf("get registry retention keep: %w", err)
	}
	if _, err := application.ValidateRegistryKeepCount(keep); err != nil {
		return application.DefaultRegistryRetentionKeep, nil
	}
	return keep, nil
}

// SetRegistryRetentionKeep persists the global keep count shared by automatic
// registry retention and manual purge. Zero means unlimited.
func (s *Store) SetRegistryRetentionKeep(ctx context.Context, keep int) error {
	if _, err := application.ValidateRegistryKeepCount(keep); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO redlaunch_settings (id) VALUES (1)`); err != nil {
		return fmt.Errorf("initialize Redlaunch settings: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE redlaunch_settings SET registry_retention_keep = ? WHERE id = 1`, keep); err != nil {
		return fmt.Errorf("save registry retention keep: %w", err)
	}
	return nil
}

// ListRegistryRetentionPolicies returns per-repository keep overrides in
// repository order.
func (s *Store) ListRegistryRetentionPolicies(ctx context.Context) ([]application.RegistryRetentionPolicy, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repository, keep_count FROM registry_retention_policies ORDER BY repository ASC`)
	if err != nil {
		return nil, fmt.Errorf("list registry retention policies: %w", err)
	}
	defer rows.Close()
	var policies []application.RegistryRetentionPolicy
	for rows.Next() {
		var policy application.RegistryRetentionPolicy
		if err := rows.Scan(&policy.Repository, &policy.KeepCount); err != nil {
			return nil, fmt.Errorf("scan registry retention policy: %w", err)
		}
		policies = append(policies, policy)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate registry retention policies: %w", err)
	}
	return policies, nil
}

// GetRegistryRetentionPolicy returns the per-repository override and whether
// one exists.
func (s *Store) GetRegistryRetentionPolicy(ctx context.Context, repository string) (int, bool, error) {
	repository, err := application.ValidateRegistryRepository(repository)
	if err != nil {
		return 0, false, err
	}
	var keep int
	err = s.db.QueryRowContext(ctx, `SELECT keep_count FROM registry_retention_policies WHERE repository = ?`, repository).Scan(&keep)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("get registry retention policy: %w", err)
	}
	return keep, true, nil
}

// SetRegistryRetentionPolicy creates or updates one repository's keep
// override. Zero means unlimited for that repository.
func (s *Store) SetRegistryRetentionPolicy(ctx context.Context, repository string, keep int) error {
	repository, err := application.ValidateRegistryRepository(repository)
	if err != nil {
		return err
	}
	if _, err := application.ValidateRegistryKeepCount(keep); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO registry_retention_policies (repository, keep_count, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(repository) DO UPDATE SET keep_count = excluded.keep_count, updated_at = excluded.updated_at`,
		repository, keep, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("save registry retention policy: %w", err)
	}
	return nil
}

// DeleteRegistryRetentionPolicy removes one repository override so the global
// default applies again. Missing policies are a no-op.
func (s *Store) DeleteRegistryRetentionPolicy(ctx context.Context, repository string) error {
	repository, err := application.ValidateRegistryRepository(repository)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM registry_retention_policies WHERE repository = ?`, repository); err != nil {
		return fmt.Errorf("delete registry retention policy: %w", err)
	}
	return nil
}

// BeginApplicationDeletion records or returns the durable deletion intent for
// one application. It intentionally has no foreign key so the tombstone
// survives metadata deletion until filesystem cleanup is complete.
func (s *Store) BeginApplicationDeletion(ctx context.Context, item application.Application, now time.Time) (application.ApplicationDeletionIntent, error) {
	if item.ID < 1 {
		return application.ApplicationDeletionIntent{}, application.ErrNotFound
	}
	nowText := now.UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO application_deletion_intents (
			application_id, application_name, folder_name, stage, state,
			last_error, created_at, updated_at
		)
		VALUES (?, ?, ?, 'schedules', 'running', '', ?, ?)
		ON CONFLICT(application_id) DO NOTHING`, item.ID, item.Name, item.FolderName, nowText, nowText)
	if err != nil {
		return application.ApplicationDeletionIntent{}, fmt.Errorf("begin application deletion: %w", err)
	}
	return s.GetApplicationDeletion(ctx, item.ID)
}

// GetApplicationDeletion returns a deletion intent, including completed
// tombstones retained for operator-visible recovery history.
func (s *Store) GetApplicationDeletion(ctx context.Context, applicationID int64) (application.ApplicationDeletionIntent, error) {
	var intent application.ApplicationDeletionIntent
	var createdAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT application_id, application_name, folder_name, stage, state,
			last_error, created_at, updated_at
		FROM application_deletion_intents
		WHERE application_id = ?`, applicationID).Scan(
		&intent.ApplicationID, &intent.Name, &intent.FolderName, &intent.Stage,
		&intent.State, &intent.LastError, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return application.ApplicationDeletionIntent{}, application.ErrNotFound
	}
	if err != nil {
		return application.ApplicationDeletionIntent{}, fmt.Errorf("get application deletion: %w", err)
	}
	intent.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return application.ApplicationDeletionIntent{}, fmt.Errorf("parse application deletion creation time: %w", err)
	}
	intent.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return application.ApplicationDeletionIntent{}, fmt.Errorf("parse application deletion update time: %w", err)
	}
	return intent, nil
}

// UpdateApplicationDeletion checkpoints one deletion stage. The error is
// bounded before storage so diagnostics cannot turn the recovery record into
// an unbounded log or data store.
func (s *Store) UpdateApplicationDeletion(ctx context.Context, applicationID int64, stage, state, detail string, at time.Time) error {
	if applicationID < 1 || strings.TrimSpace(stage) == "" || strings.TrimSpace(state) == "" {
		return errors.New("application deletion checkpoint is invalid")
	}
	detail = strings.TrimSpace(detail)
	if len(detail) > 2048 {
		detail = detail[:2048]
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE application_deletion_intents
		SET stage = ?, state = ?, last_error = ?, updated_at = ?
		WHERE application_id = ?`, stage, state, detail, at.UTC().Format(time.RFC3339Nano), applicationID)
	if err != nil {
		return fmt.Errorf("update application deletion: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read updated application deletion count: %w", err)
	}
	if affected == 0 {
		return application.ErrNotFound
	}
	return nil
}

// IsApplicationDeletionActive lets backup operations reject new work after a
// deletion intent has been recorded.
func (s *Store) IsApplicationDeletionActive(ctx context.Context, applicationID int64) (bool, error) {
	var state string
	err := s.db.QueryRowContext(ctx, `
		SELECT state FROM application_deletion_intents
		WHERE application_id = ?`, applicationID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check application deletion: %w", err)
	}
	return state != "complete", nil
}

// IsApplicationFolderDeletionActive reports whether an incomplete deletion
// tombstone still reserves a folder name. Folder names must not be reused
// until the previous deletion is durably complete; otherwise a retried
// deletion could remove a replacement application's folder.
func (s *Store) IsApplicationFolderDeletionActive(ctx context.Context, folderName string) (bool, error) {
	if strings.TrimSpace(folderName) == "" {
		return false, errors.New("application folder name is required")
	}
	var state string
	err := s.db.QueryRowContext(ctx, `
		SELECT state FROM application_deletion_intents
		WHERE folder_name = ? AND state != 'complete'
		ORDER BY updated_at DESC, application_id DESC
		LIMIT 1`, folderName).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check application folder deletion: %w", err)
	}
	return true, nil
}

// ListIncompleteApplicationDeletions returns deletion tombstones that have
// not reached completion, newest first. The HTTP layer uses this to offer a
// continue/retry entry point instead of only rejecting folder reuse.
func (s *Store) ListIncompleteApplicationDeletions(ctx context.Context) ([]application.ApplicationDeletionIntent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT application_id, application_name, folder_name, stage, state,
			last_error, created_at, updated_at
		FROM application_deletion_intents
		WHERE state != 'complete'
		ORDER BY updated_at DESC, application_id DESC`)
	if err != nil {
		return nil, fmt.Errorf("list incomplete application deletions: %w", err)
	}
	defer rows.Close()
	intents := []application.ApplicationDeletionIntent{}
	for rows.Next() {
		var intent application.ApplicationDeletionIntent
		var createdAt, updatedAt string
		if err := rows.Scan(
			&intent.ApplicationID, &intent.Name, &intent.FolderName, &intent.Stage,
			&intent.State, &intent.LastError, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan incomplete application deletion: %w", err)
		}
		intent.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse application deletion creation time: %w", err)
		}
		intent.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse application deletion update time: %w", err)
		}
		intents = append(intents, intent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate incomplete application deletions: %w", err)
	}
	return intents, nil
}

// BeginServiceDeletion records or returns the durable deletion intent for one
// service. It has no foreign key so the tombstone survives service metadata
// deletion until cleanup is complete. A completed tombstone for a currently
// registered service starts over: the name was reused after a finished
// deletion.
func (s *Store) BeginServiceDeletion(ctx context.Context, applicationID int64, serviceName string, now time.Time) (application.ServiceDeletionIntent, error) {
	if applicationID < 1 || strings.TrimSpace(serviceName) == "" {
		return application.ServiceDeletionIntent{}, application.ErrServiceNotFound
	}
	nowText := now.UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM service_deletion_intents
		WHERE application_id = ? AND service_name = ? AND state = 'complete'`, applicationID, serviceName); err != nil {
		return application.ServiceDeletionIntent{}, fmt.Errorf("clear completed service deletion: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO service_deletion_intents (
			application_id, service_name, stage, state,
			last_error, created_at, updated_at
		)
		VALUES (?, ?, 'schedules', 'running', '', ?, ?)
		ON CONFLICT(application_id, service_name) DO NOTHING`, applicationID, serviceName, nowText, nowText); err != nil {
		return application.ServiceDeletionIntent{}, fmt.Errorf("begin service deletion: %w", err)
	}
	return s.GetServiceDeletion(ctx, applicationID, serviceName)
}

// GetServiceDeletion returns a service deletion intent, including completed
// tombstones retained for operator-visible recovery history.
func (s *Store) GetServiceDeletion(ctx context.Context, applicationID int64, serviceName string) (application.ServiceDeletionIntent, error) {
	var intent application.ServiceDeletionIntent
	var createdAt, updatedAt string
	var volumes sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT application_id, service_name, stage, state,
			last_error, created_at, updated_at, volumes
		FROM service_deletion_intents
		WHERE application_id = ? AND service_name = ?`, applicationID, serviceName).Scan(
		&intent.ApplicationID, &intent.ServiceName, &intent.Stage,
		&intent.State, &intent.LastError, &createdAt, &updatedAt, &volumes)
	if errors.Is(err, sql.ErrNoRows) {
		return application.ServiceDeletionIntent{}, application.ErrServiceNotFound
	}
	if err != nil {
		return application.ServiceDeletionIntent{}, fmt.Errorf("get service deletion: %w", err)
	}
	if volumes.Valid {
		if err := json.Unmarshal([]byte(volumes.String), &intent.Volumes); err != nil {
			return application.ServiceDeletionIntent{}, fmt.Errorf("decode service deletion volumes: %w", err)
		}
	}
	intent.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return application.ServiceDeletionIntent{}, fmt.Errorf("parse service deletion creation time: %w", err)
	}
	intent.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return application.ServiceDeletionIntent{}, fmt.Errorf("parse service deletion update time: %w", err)
	}
	return intent, nil
}

// UpdateServiceDeletion checkpoints one service deletion stage. The error is
// bounded before storage so diagnostics cannot turn the recovery record into
// an unbounded log.
func (s *Store) UpdateServiceDeletion(ctx context.Context, applicationID int64, serviceName, stage, state, detail string, at time.Time) error {
	if applicationID < 1 || strings.TrimSpace(serviceName) == "" || strings.TrimSpace(stage) == "" || strings.TrimSpace(state) == "" {
		return errors.New("service deletion checkpoint is invalid")
	}
	detail = strings.TrimSpace(detail)
	if len(detail) > 2048 {
		detail = detail[:2048]
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE service_deletion_intents
		SET stage = ?, state = ?, last_error = ?, updated_at = ?
		WHERE application_id = ? AND service_name = ?`, stage, state, detail, at.UTC().Format(time.RFC3339Nano), applicationID, serviceName)
	if err != nil {
		return fmt.Errorf("update service deletion: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read updated service deletion count: %w", err)
	}
	if affected == 0 {
		return application.ErrServiceNotFound
	}
	return nil
}

// CreateBackup records one completed backup file.
func (s *Store) CreateBackup(ctx context.Context, backup application.Backup) (application.Backup, error) {
	if backup.CreatedAt.IsZero() {
		backup.CreatedAt = time.Now().UTC()
	}
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO backups (service_id, file_name, created_at, size_bytes)
		VALUES (?, ?, ?, ?)`,
		backup.ServiceID,
		backup.FileName,
		backup.CreatedAt.Format(time.RFC3339Nano),
		backup.SizeBytes,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return application.Backup{}, application.ErrBackupAlreadyExists
		}
		return application.Backup{}, fmt.Errorf("create backup record: %w", err)
	}
	backup.ID, err = result.LastInsertId()
	if err != nil {
		return application.Backup{}, fmt.Errorf("read backup ID: %w", err)
	}
	return backup, nil
}

// ListBackups returns completed backup files newest first.
func (s *Store) ListBackups(ctx context.Context, serviceID int64) ([]application.Backup, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, service_id, file_name, created_at, size_bytes
		FROM backups
		WHERE service_id = ?
		ORDER BY created_at DESC, id DESC`, serviceID)
	if err != nil {
		return nil, fmt.Errorf("list backups: %w", err)
	}
	defer rows.Close()

	var backups []application.Backup
	for rows.Next() {
		var backup application.Backup
		var createdAt string
		if err := rows.Scan(&backup.ID, &backup.ServiceID, &backup.FileName, &createdAt, &backup.SizeBytes); err != nil {
			return nil, fmt.Errorf("scan backup: %w", err)
		}
		backup.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse backup timestamp: %w", err)
		}
		backups = append(backups, backup)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate backups: %w", err)
	}
	return backups, nil
}

// DeleteBackup removes one backup record scoped to its service.
func (s *Store) DeleteBackup(ctx context.Context, serviceID int64, fileName string) error {
	result, err := s.db.ExecContext(ctx, `
		DELETE FROM backups
		WHERE service_id = ? AND file_name = ?`, serviceID, fileName)
	if err != nil {
		return fmt.Errorf("delete backup record: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read deleted backup count: %w", err)
	}
	if affected == 0 {
		return application.ErrBackupNotFound
	}
	return nil
}

// ListDomains returns an application's domain names in creation order.
func (s *Store) ListDomains(ctx context.Context, applicationID int64) ([]application.Domain, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, application_id, name
		FROM domains
		WHERE application_id = ?
		ORDER BY id ASC`, applicationID)
	if err != nil {
		return nil, fmt.Errorf("list application domains: %w", err)
	}
	defer rows.Close()

	var domains []application.Domain
	for rows.Next() {
		var item application.Domain
		if err := rows.Scan(&item.ID, &item.ApplicationID, &item.Name); err != nil {
			return nil, fmt.Errorf("scan application domain: %w", err)
		}
		domains = append(domains, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate application domains: %w", err)
	}
	return domains, nil
}

// GetDomain returns one domain associated with an application.
func (s *Store) GetDomain(ctx context.Context, applicationID, domainID int64) (application.Domain, error) {
	var item application.Domain
	err := s.db.QueryRowContext(ctx, `
		SELECT id, application_id, name
		FROM domains
		WHERE application_id = ? AND id = ?`, applicationID, domainID).Scan(&item.ID, &item.ApplicationID, &item.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return application.Domain{}, application.ErrDomainNotFound
	}
	if err != nil {
		return application.Domain{}, fmt.Errorf("get application domain: %w", err)
	}
	return item, nil
}

// ListRoutings returns the mappings for one application's associated domain
// in creation order.
func (s *Store) ListRoutings(ctx context.Context, applicationID, domainID int64) ([]application.Routing, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, r.application_id, r.domain_id, d.name, r.subdomain,
			r.path, r.service_name, r.service_port, r.service_path
		FROM routings r
		JOIN domains d ON d.id = r.domain_id AND d.application_id = r.application_id
		WHERE r.application_id = ? AND r.domain_id = ?
		ORDER BY r.id ASC`, applicationID, domainID)
	if err != nil {
		return nil, fmt.Errorf("list application routings: %w", err)
	}
	defer rows.Close()

	return scanRoutings(rows)
}

// ListAllRoutings returns all mappings with their associated domain names.
// It is used when regenerating the shared Caddy configuration.
func (s *Store) ListAllRoutings(ctx context.Context) ([]application.Routing, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, r.application_id, r.domain_id, d.name, r.subdomain,
			r.path, r.service_name, r.service_port, r.service_path
		FROM routings r
		JOIN domains d ON d.id = r.domain_id AND d.application_id = r.application_id
		ORDER BY r.id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list all routings: %w", err)
	}
	defer rows.Close()

	return scanRoutings(rows)
}

// GetRouting returns one mapping scoped to its application and domain.
func (s *Store) GetRouting(ctx context.Context, applicationID, domainID, routingID int64) (application.Routing, error) {
	var item application.Routing
	err := s.db.QueryRowContext(ctx, `
		SELECT r.id, r.application_id, r.domain_id, d.name, r.subdomain,
			r.path, r.service_name, r.service_port, r.service_path
		FROM routings r
		JOIN domains d ON d.id = r.domain_id AND d.application_id = r.application_id
		WHERE r.application_id = ? AND r.domain_id = ? AND r.id = ?`, applicationID, domainID, routingID).
		Scan(&item.ID, &item.ApplicationID, &item.DomainID, &item.DomainName, &item.Subdomain, &item.Path, &item.ServiceName, &item.ServicePort, &item.ServicePath)
	if errors.Is(err, sql.ErrNoRows) {
		return application.Routing{}, application.ErrRoutingNotFound
	}
	if err != nil {
		return application.Routing{}, fmt.Errorf("get application routing: %w", err)
	}
	return item, nil
}

func scanRoutings(rows *sql.Rows) ([]application.Routing, error) {
	var routings []application.Routing
	for rows.Next() {
		var item application.Routing
		if err := rows.Scan(
			&item.ID,
			&item.ApplicationID,
			&item.DomainID,
			&item.DomainName,
			&item.Subdomain,
			&item.Path,
			&item.ServiceName,
			&item.ServicePort,
			&item.ServicePath,
		); err != nil {
			return nil, fmt.Errorf("scan application routing: %w", err)
		}
		routings = append(routings, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate application routings: %w", err)
	}
	return routings, nil
}

// Create persists an application and returns it with its database ID.
func (s *Store) Create(ctx context.Context, item application.Application) (application.Application, error) {
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}

	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1
		FROM applications
		WHERE name = ? OR folder_name = ?
		LIMIT 1`, item.Name, item.FolderName).Scan(&exists)
	if err == nil {
		return application.Application{}, application.ErrAlreadyExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return application.Application{}, fmt.Errorf("check application uniqueness: %w", err)
	}

	result, err := s.db.ExecContext(ctx, `
		INSERT INTO applications (name, folder_name, created_at)
		VALUES (?, ?, ?)`, item.Name, item.FolderName, item.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		if isUniqueConstraint(err) {
			return application.Application{}, application.ErrAlreadyExists
		}
		return application.Application{}, fmt.Errorf("create application: %w", err)
	}
	item.ID, err = result.LastInsertId()
	if err != nil {
		return application.Application{}, fmt.Errorf("read application ID: %w", err)
	}
	return item, nil
}

// CreateApplication is an explicit alias for callers that prefer repository
// methods named after the resource.
func (s *Store) CreateApplication(ctx context.Context, item application.Application) (application.Application, error) {
	return s.Create(ctx, item)
}

// DeleteApplication removes an application's metadata. Related services,
// domains, routings, backup schedules, and backup records are removed by the
// database's foreign-key cascades.
func (s *Store) DeleteApplication(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, `
		DELETE FROM applications
		WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete application: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read deleted application count: %w", err)
	}
	if affected == 0 {
		return application.ErrNotFound
	}
	return nil
}

// UpdateApplicationName changes an application's display name and returns
// the updated record. The folder name is untouched, so no managed files,
// Compose configuration, or Docker resources are affected.
func (s *Store) UpdateApplicationName(ctx context.Context, id int64, name string) (application.Application, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE applications
		SET name = ?
		WHERE id = ?`, name, id)
	if err != nil {
		if isUniqueConstraint(err) {
			return application.Application{}, application.ErrAlreadyExists
		}
		return application.Application{}, fmt.Errorf("update application name: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return application.Application{}, fmt.Errorf("read updated application count: %w", err)
	}
	if affected == 0 {
		return application.Application{}, application.ErrNotFound
	}
	return s.Get(ctx, id)
}

// CreateService persists service metadata and returns it with its database ID.
// Secrets are deliberately not part of the service record.
func (s *Store) CreateService(ctx context.Context, item application.Service) (application.Service, error) {
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}
	if item.Type == "" {
		item.Type = "generic"
	}
	result, err := s.db.ExecContext(ctx, serviceInsertSQL,
		item.ApplicationID,
		item.Name,
		item.Type,
		item.ImageName,
		item.PostgresVersion,
		item.DatabaseName,
		item.DatabaseUser,
		item.RedisVersion,
		item.RedisPort,
		redisPersistValue(item.RedisPersistToDisk),
		item.CreatedAt.Format(time.RFC3339Nano),
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return application.Service{}, application.ErrServiceAlreadyExists
		}
		return application.Service{}, fmt.Errorf("create application service: %w", err)
	}
	item.ID, err = result.LastInsertId()
	if err != nil {
		return application.Service{}, fmt.Errorf("read application service ID: %w", err)
	}
	return item, nil
}

const serviceInsertSQL = `
		INSERT INTO services (
			application_id, name, service_type, image_name, postgres_version,
			database_name, database_user, redis_version, redis_port,
			redis_persist_to_disk, created_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func redisPersistValue(persist bool) int {
	if persist {
		return 1
	}
	return 0
}

// CreateServices persists a set of service records in one SQLite transaction.
// Compose import uses this path so metadata cannot be partially registered.
func (s *Store) CreateServices(ctx context.Context, items []application.Service) ([]application.Service, error) {
	if len(items) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin application service transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	created := make([]application.Service, 0, len(items))
	for _, item := range items {
		if item.CreatedAt.IsZero() {
			item.CreatedAt = time.Now().UTC()
		}
		if item.Type == "" {
			item.Type = "generic"
		}
		result, err := tx.ExecContext(ctx, serviceInsertSQL,
			item.ApplicationID,
			item.Name,
			item.Type,
			item.ImageName,
			item.PostgresVersion,
			item.DatabaseName,
			item.DatabaseUser,
			item.RedisVersion,
			item.RedisPort,
			redisPersistValue(item.RedisPersistToDisk),
			item.CreatedAt.Format(time.RFC3339Nano),
		)
		if err != nil {
			if isUniqueConstraint(err) {
				return nil, application.ErrServiceAlreadyExists
			}
			return nil, fmt.Errorf("create application service: %w", err)
		}
		item.ID, err = result.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("read application service ID: %w", err)
		}
		created = append(created, item)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit application service transaction: %w", err)
	}
	return created, nil
}

// UpdateServiceImage changes one service's image metadata. It is used when an
// application container definition is edited; other service metadata remains
// the source of truth in the Compose file.
func (s *Store) UpdateServiceImage(ctx context.Context, applicationID int64, serviceName, imageName string) (application.Service, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE services
		SET image_name = ?
		WHERE application_id = ? AND name = ?`, imageName, applicationID, serviceName)
	if err != nil {
		return application.Service{}, fmt.Errorf("update application service: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return application.Service{}, fmt.Errorf("read updated application service count: %w", err)
	}
	if affected == 0 {
		return application.Service{}, application.ErrServiceNotFound
	}
	var item application.Service
	var createdAt string
	var redisPersistToDisk int
	err = s.db.QueryRowContext(ctx, `
		SELECT id, application_id, name, service_type, image_name, postgres_version, database_name, database_user,
			redis_version, redis_port, redis_persist_to_disk, created_at
		FROM services
		WHERE application_id = ? AND name = ?`, applicationID, serviceName).Scan(
		&item.ID,
		&item.ApplicationID,
		&item.Name,
		&item.Type,
		&item.ImageName,
		&item.PostgresVersion,
		&item.DatabaseName,
		&item.DatabaseUser,
		&item.RedisVersion,
		&item.RedisPort,
		&redisPersistToDisk,
		&createdAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return application.Service{}, application.ErrServiceNotFound
		}
		return application.Service{}, fmt.Errorf("get updated application service: %w", err)
	}
	item.RedisPersistToDisk = redisPersistToDisk != 0
	item.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return application.Service{}, fmt.Errorf("parse application service timestamp: %w", err)
	}
	return item, nil
}

// UpdateServiceDatabaseUser changes one PostgreSQL service's database role
// metadata. It is used by credential rotation; the Compose environment files
// remain the runtime source of truth.
func (s *Store) UpdateServiceDatabaseUser(ctx context.Context, applicationID int64, serviceName, databaseUser string) (application.Service, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE services
		SET database_user = ?
		WHERE application_id = ? AND name = ?`, databaseUser, applicationID, serviceName)
	if err != nil {
		return application.Service{}, fmt.Errorf("update application service: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return application.Service{}, fmt.Errorf("read updated application service count: %w", err)
	}
	if affected == 0 {
		return application.Service{}, application.ErrServiceNotFound
	}
	var item application.Service
	var createdAt string
	var redisPersistToDisk int
	err = s.db.QueryRowContext(ctx, `
		SELECT id, application_id, name, service_type, image_name, postgres_version, database_name, database_user,
			redis_version, redis_port, redis_persist_to_disk, created_at
		FROM services
		WHERE application_id = ? AND name = ?`, applicationID, serviceName).Scan(
		&item.ID,
		&item.ApplicationID,
		&item.Name,
		&item.Type,
		&item.ImageName,
		&item.PostgresVersion,
		&item.DatabaseName,
		&item.DatabaseUser,
		&item.RedisVersion,
		&item.RedisPort,
		&redisPersistToDisk,
		&createdAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return application.Service{}, application.ErrServiceNotFound
		}
		return application.Service{}, fmt.Errorf("get updated application service: %w", err)
	}
	item.RedisPersistToDisk = redisPersistToDisk != 0
	item.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return application.Service{}, fmt.Errorf("parse application service timestamp: %w", err)
	}
	return item, nil
}

// DeleteService removes one service's metadata from an application.
func (s *Store) DeleteService(ctx context.Context, applicationID int64, serviceName string) error {
	result, err := s.db.ExecContext(ctx, `
		DELETE FROM services
		WHERE application_id = ? AND name = ?`, applicationID, serviceName)
	if err != nil {
		return fmt.Errorf("delete application service: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read deleted application service count: %w", err)
	}
	if affected == 0 {
		return application.ErrServiceNotFound
	}
	return nil
}

// CreateDomain persists a domain name associated with an application.
func (s *Store) CreateDomain(ctx context.Context, item application.Domain) (application.Domain, error) {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO domains (application_id, name)
		VALUES (?, ?)`, item.ApplicationID, item.Name)
	if err != nil {
		if isUniqueConstraint(err) {
			return application.Domain{}, application.ErrDomainAlreadyExists
		}
		return application.Domain{}, fmt.Errorf("create application domain: %w", err)
	}
	item.ID, err = result.LastInsertId()
	if err != nil {
		return application.Domain{}, fmt.Errorf("read application domain ID: %w", err)
	}
	return item, nil
}

// DeleteDomain removes one domain name from an application.
func (s *Store) DeleteDomain(ctx context.Context, applicationID int64, domainName string) error {
	result, err := s.db.ExecContext(ctx, `
		DELETE FROM domains
		WHERE application_id = ? AND name = ?`, applicationID, domainName)
	if err != nil {
		return fmt.Errorf("delete application domain: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read deleted application domain count: %w", err)
	}
	if affected == 0 {
		return application.ErrDomainNotFound
	}
	return nil
}

// CreateRouting persists one mapping for an application's associated domain.
func (s *Store) CreateRouting(ctx context.Context, item application.Routing) (application.Routing, error) {
	servicePort, err := application.ValidateRoutingPort(item.ServicePort)
	if err != nil {
		return application.Routing{}, err
	}
	item.ServicePort = servicePort
	var exists int
	err = s.db.QueryRowContext(ctx, `
		SELECT 1
		FROM domains
		WHERE application_id = ? AND id = ?`, item.ApplicationID, item.DomainID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return application.Routing{}, application.ErrDomainNotFound
	}
	if err != nil {
		return application.Routing{}, fmt.Errorf("check routing domain: %w", err)
	}

	result, err := s.db.ExecContext(ctx, `
		INSERT INTO routings (application_id, domain_id, subdomain, path, service_name, service_port, service_path)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		item.ApplicationID,
		item.DomainID,
		item.Subdomain,
		item.Path,
		item.ServiceName,
		item.ServicePort,
		item.ServicePath,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return application.Routing{}, application.ErrRoutingAlreadyExists
		}
		return application.Routing{}, fmt.Errorf("create application routing: %w", err)
	}
	item.ID, err = result.LastInsertId()
	if err != nil {
		return application.Routing{}, fmt.Errorf("read application routing ID: %w", err)
	}
	return item, nil
}

// UpdateRouting changes one mapping scoped to its application and domain.
func (s *Store) UpdateRouting(ctx context.Context, item application.Routing) error {
	servicePort, err := application.ValidateRoutingPort(item.ServicePort)
	if err != nil {
		return err
	}
	item.ServicePort = servicePort
	result, err := s.db.ExecContext(ctx, `
		UPDATE routings
		SET subdomain = ?, path = ?, service_name = ?, service_port = ?, service_path = ?
		WHERE id = ? AND application_id = ? AND domain_id = ?`,
		item.Subdomain,
		item.Path,
		item.ServiceName,
		item.ServicePort,
		item.ServicePath,
		item.ID,
		item.ApplicationID,
		item.DomainID,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return application.ErrRoutingAlreadyExists
		}
		return fmt.Errorf("update application routing: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read updated application routing count: %w", err)
	}
	if affected == 0 {
		return application.ErrRoutingNotFound
	}
	return nil
}

// DeleteRouting removes one mapping scoped to its application and domain.
func (s *Store) DeleteRouting(ctx context.Context, applicationID, domainID, routingID int64) error {
	result, err := s.db.ExecContext(ctx, `
		DELETE FROM routings
		WHERE id = ? AND application_id = ? AND domain_id = ?`, routingID, applicationID, domainID)
	if err != nil {
		return fmt.Errorf("delete application routing: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read deleted application routing count: %w", err)
	}
	if affected == 0 {
		return application.ErrRoutingNotFound
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("create migration table: %w", err)
	}

	var applicationMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 1`).Scan(&applicationMigrationApplied); err != nil {
		return fmt.Errorf("check application migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS applications (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			folder_name TEXT NOT NULL UNIQUE,
			created_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("create applications table: %w", err)
	}
	if applicationMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (1, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record application migration: %w", err)
		}
	}

	var servicesMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 2`).Scan(&servicesMigrationApplied); err != nil {
		return fmt.Errorf("check services migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS services (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			application_id INTEGER NOT NULL,
			name TEXT NOT NULL,
			created_at TEXT NOT NULL,
			UNIQUE (application_id, name),
			FOREIGN KEY (application_id) REFERENCES applications (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create services table: %w", err)
	}
	if servicesMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (2, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record services migration: %w", err)
		}
	}

	var serviceMetadataMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 3`).Scan(&serviceMetadataMigrationApplied); err != nil {
		return fmt.Errorf("check service metadata migration: %w", err)
	}
	if serviceMetadataMigrationApplied == 0 {
		for _, statement := range []string{
			`ALTER TABLE services ADD COLUMN service_type TEXT NOT NULL DEFAULT 'generic'`,
			`ALTER TABLE services ADD COLUMN postgres_version TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE services ADD COLUMN database_name TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE services ADD COLUMN database_user TEXT NOT NULL DEFAULT ''`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("add service metadata column: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (3, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record service metadata migration: %w", err)
		}
	}

	var redisServiceMetadataMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 4`).Scan(&redisServiceMetadataMigrationApplied); err != nil {
		return fmt.Errorf("check Redis service metadata migration: %w", err)
	}
	if redisServiceMetadataMigrationApplied == 0 {
		for _, statement := range []string{
			`ALTER TABLE services ADD COLUMN redis_version TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE services ADD COLUMN redis_port TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE services ADD COLUMN redis_persist_to_disk INTEGER NOT NULL DEFAULT 0`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("add Redis service metadata column: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (4, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record Redis service metadata migration: %w", err)
		}
	}

	var domainsMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 5`).Scan(&domainsMigrationApplied); err != nil {
		return fmt.Errorf("check domains migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS domains (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			application_id INTEGER NOT NULL,
			name TEXT NOT NULL COLLATE NOCASE,
			UNIQUE (application_id, name),
			FOREIGN KEY (application_id) REFERENCES applications (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create domains table: %w", err)
	}
	if domainsMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (5, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record domains migration: %w", err)
		}
	}

	var routingsMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 6`).Scan(&routingsMigrationApplied); err != nil {
		return fmt.Errorf("check routings migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS routings (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			application_id INTEGER NOT NULL,
			domain_id INTEGER NOT NULL,
			subdomain TEXT NOT NULL COLLATE NOCASE,
			path TEXT NOT NULL,
			service_name TEXT NOT NULL,
			service_path TEXT NOT NULL,
			UNIQUE (application_id, domain_id, subdomain, path),
			FOREIGN KEY (application_id) REFERENCES applications (id) ON DELETE CASCADE,
			FOREIGN KEY (domain_id) REFERENCES domains (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create routings table: %w", err)
	}
	if routingsMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (6, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record routings migration: %w", err)
		}
	}

	var applicationImageMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 7`).Scan(&applicationImageMigrationApplied); err != nil {
		return fmt.Errorf("check application image migration: %w", err)
	}
	if applicationImageMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			ALTER TABLE services ADD COLUMN image_name TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add application image metadata column: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (7, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record application image migration: %w", err)
		}
	}

	var backupsMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 8`).Scan(&backupsMigrationApplied); err != nil {
		return fmt.Errorf("check backups migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS backup_schedules (
			service_id INTEGER PRIMARY KEY,
			enabled INTEGER NOT NULL DEFAULT 0,
			schedule_type TEXT NOT NULL DEFAULT 'daily',
			hour INTEGER NOT NULL DEFAULT 3,
			minute INTEGER NOT NULL DEFAULT 0,
			weekday TEXT NOT NULL DEFAULT '',
			retention_days INTEGER NOT NULL DEFAULT 14,
			backup_location TEXT NOT NULL,
			last_backup_at TEXT NOT NULL DEFAULT '',
			last_backup_status TEXT NOT NULL DEFAULT '',
			last_backup_size INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY (service_id) REFERENCES services (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create backup schedules table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS backups (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			service_id INTEGER NOT NULL,
			file_name TEXT NOT NULL,
			created_at TEXT NOT NULL,
			size_bytes INTEGER NOT NULL,
			UNIQUE (service_id, file_name),
			FOREIGN KEY (service_id) REFERENCES services (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create backups table: %w", err)
	}
	if backupsMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (8, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record backups migration: %w", err)
		}
	}

	var authorizedEmailsMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 9`).Scan(&authorizedEmailsMigrationApplied); err != nil {
		return fmt.Errorf("check authorized emails migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS authorized_emails (
			email TEXT PRIMARY KEY COLLATE NOCASE,
			created_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("create authorized emails table: %w", err)
	}
	if authorizedEmailsMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (9, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record authorized emails migration: %w", err)
		}
	}

	var redlaunchSettingsMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 10`).Scan(&redlaunchSettingsMigrationApplied); err != nil {
		return fmt.Errorf("check Redlaunch settings migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS redlaunch_settings (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			public_access_enabled INTEGER NOT NULL DEFAULT 0 CHECK (public_access_enabled IN (0, 1)),
			public_access_domain TEXT NOT NULL DEFAULT ''
		)`); err != nil {
		return fmt.Errorf("create Redlaunch settings table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO redlaunch_settings (id)
		VALUES (1)`); err != nil {
		return fmt.Errorf("initialize Redlaunch settings: %w", err)
	}
	if redlaunchSettingsMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (10, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record Redlaunch settings migration: %w", err)
		}
	}

	var githubActionsMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 11`).Scan(&githubActionsMigrationApplied); err != nil {
		return fmt.Errorf("check GitHub Actions migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS github_actions_integrations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			application_id INTEGER NOT NULL UNIQUE,
			repository TEXT NOT NULL,
			branch TEXT NOT NULL,
			dockerfile TEXT NOT NULL,
			build_context TEXT NOT NULL,
			service_name TEXT NOT NULL,
			image_name TEXT NOT NULL,
			server_host TEXT NOT NULL,
			server_port INTEGER NOT NULL,
			ssh_username TEXT NOT NULL,
			public_key TEXT NOT NULL,
			key_fingerprint TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			FOREIGN KEY (application_id) REFERENCES applications (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create GitHub Actions integrations table: %w", err)
	}
	if githubActionsMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (11, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record GitHub Actions migration: %w", err)
		}
	}

	var routingPortMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 12`).Scan(&routingPortMigrationApplied); err != nil {
		return fmt.Errorf("check routing port migration: %w", err)
	}
	if routingPortMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			ALTER TABLE routings ADD COLUMN service_port INTEGER NOT NULL DEFAULT 80`); err != nil {
			return fmt.Errorf("add routing service port column: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (12, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record routing port migration: %w", err)
		}
	}

	var operationsMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 13`).Scan(&operationsMigrationApplied); err != nil {
		return fmt.Errorf("check operations migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS backup_leases (
			service_id INTEGER PRIMARY KEY,
			operation TEXT NOT NULL,
			token TEXT NOT NULL,
			acquired_at TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			FOREIGN KEY (service_id) REFERENCES services (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create backup leases table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS application_deletion_intents (
			application_id INTEGER PRIMARY KEY,
			application_name TEXT NOT NULL,
			folder_name TEXT NOT NULL,
			stage TEXT NOT NULL,
			state TEXT NOT NULL,
			last_error TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("create application deletion intents table: %w", err)
	}
	if operationsMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (13, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record operations migration: %w", err)
		}
	}

	var serviceDeletionMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 14`).Scan(&serviceDeletionMigrationApplied); err != nil {
		return fmt.Errorf("check service deletion migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS service_deletion_intents (
			application_id INTEGER NOT NULL,
			service_name TEXT NOT NULL,
			stage TEXT NOT NULL,
			state TEXT NOT NULL,
			last_error TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (application_id, service_name)
		)`); err != nil {
		return fmt.Errorf("create service deletion intents table: %w", err)
	}
	if serviceDeletionMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (14, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record service deletion migration: %w", err)
		}
	}

	var redlaunchDomainsMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 15`).Scan(&redlaunchDomainsMigrationApplied); err != nil {
		return fmt.Errorf("check Redlaunch domains migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS redlaunch_domains (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE COLLATE NOCASE
		)`); err != nil {
		return fmt.Errorf("create Redlaunch domains table: %w", err)
	}
	if redlaunchDomainsMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (15, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record Redlaunch domains migration: %w", err)
		}
	}

	var serverSSHKeysMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 16`).Scan(&serverSSHKeysMigrationApplied); err != nil {
		return fmt.Errorf("check server SSH keys migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS server_ssh_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			display_name TEXT NOT NULL,
			public_key TEXT NOT NULL UNIQUE,
			key_fingerprint TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("create server SSH keys table: %w", err)
	}
	if serverSSHKeysMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (16, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record server SSH keys migration: %w", err)
		}
	}

	var serverSSHKeyRestrictionMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 17`).Scan(&serverSSHKeyRestrictionMigrationApplied); err != nil {
		return fmt.Errorf("check server SSH key restriction migration: %w", err)
	}
	if serverSSHKeyRestrictionMigrationApplied == 0 {
		for _, statement := range []string{
			`ALTER TABLE server_ssh_keys ADD COLUMN application_id INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE server_ssh_keys ADD COLUMN service_name TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE server_ssh_keys ADD COLUMN permit_open TEXT NOT NULL DEFAULT ''`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("add server SSH key restriction column: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (17, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record server SSH key restriction migration: %w", err)
		}
	}

	var apiTokensMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 18`).Scan(&apiTokensMigrationApplied); err != nil {
		return fmt.Errorf("check API tokens migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS api_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			display_name TEXT NOT NULL,
			prefix TEXT NOT NULL,
			token_hash BLOB NOT NULL UNIQUE,
			application_id INTEGER NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
			scope TEXT NOT NULL,
			created_at TEXT NOT NULL,
			expires_at TEXT,
			last_used_at TEXT,
			FOREIGN KEY (application_id) REFERENCES applications (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create API tokens table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_api_tokens_application_id
		ON api_tokens (application_id)`); err != nil {
		return fmt.Errorf("create API tokens application index: %w", err)
	}
	if apiTokensMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (18, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record API tokens migration: %w", err)
		}
	}

	var deploymentRemovalMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 19`).Scan(&deploymentRemovalMigrationApplied); err != nil {
		return fmt.Errorf("check deployment removal migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS github_actions_integrations`); err != nil {
		return fmt.Errorf("drop GitHub Actions integrations table: %w", err)
	}
	for _, statement := range []string{
		`ALTER TABLE server_ssh_keys DROP COLUMN application_id`,
		`ALTER TABLE server_ssh_keys DROP COLUMN service_name`,
		`ALTER TABLE server_ssh_keys DROP COLUMN permit_open`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "no such column") {
				return fmt.Errorf("drop server SSH key restriction column: %w", err)
			}
		}
	}
	if deploymentRemovalMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (19, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record deployment removal migration: %w", err)
		}
	}

	var registryRetentionMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 20`).Scan(&registryRetentionMigrationApplied); err != nil {
		return fmt.Errorf("check registry retention migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS registry_retention_policies (
			repository TEXT PRIMARY KEY,
			keep_count INTEGER NOT NULL,
			updated_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("create registry retention policies table: %w", err)
	}
	if registryRetentionMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE redlaunch_settings ADD COLUMN registry_default_keep INTEGER NOT NULL DEFAULT 5`); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				return fmt.Errorf("add registry default keep column: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (20, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record registry retention migration: %w", err)
		}
	}

	var managedDatabasesMigrationApplied int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM schema_migrations
		WHERE version = 21`).Scan(&managedDatabasesMigrationApplied); err != nil {
		return fmt.Errorf("check managed databases migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS managed_database_cluster (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
			provider TEXT NOT NULL DEFAULT '',
			version TEXT NOT NULL DEFAULT '',
			default_user TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT ''
		)`); err != nil {
		return fmt.Errorf("create managed database cluster table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS managed_databases (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			owner TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("create managed databases table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS managed_database_users (
			username TEXT PRIMARY KEY,
			created_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("create managed database users table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS managed_database_grants (
			username TEXT NOT NULL,
			database_name TEXT NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY (username, database_name),
			FOREIGN KEY (username) REFERENCES managed_database_users (username) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create managed database grants table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS managed_database_backup_schedules (
			database_id INTEGER PRIMARY KEY,
			enabled INTEGER NOT NULL DEFAULT 0,
			schedule_type TEXT NOT NULL DEFAULT 'daily',
			hour INTEGER NOT NULL DEFAULT 3,
			minute INTEGER NOT NULL DEFAULT 0,
			weekday TEXT NOT NULL DEFAULT '',
			retention_days INTEGER NOT NULL DEFAULT 14,
			backup_location TEXT NOT NULL,
			last_backup_at TEXT NOT NULL DEFAULT '',
			last_backup_status TEXT NOT NULL DEFAULT '',
			last_backup_size INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY (database_id) REFERENCES managed_databases (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create managed database backup schedules table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS managed_database_backups (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			service_id INTEGER NOT NULL,
			file_name TEXT NOT NULL,
			created_at TEXT NOT NULL,
			size_bytes INTEGER NOT NULL,
			UNIQUE (service_id, file_name),
			FOREIGN KEY (service_id) REFERENCES managed_databases (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create managed database backups table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS managed_database_backup_leases (
			database_id INTEGER PRIMARY KEY,
			operation TEXT NOT NULL,
			token TEXT NOT NULL,
			acquired_at TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			FOREIGN KEY (database_id) REFERENCES managed_databases (id) ON DELETE CASCADE
		)`); err != nil {
		return fmt.Errorf("create managed database backup leases table: %w", err)
	}
	if managedDatabasesMigrationApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_migrations (version, applied_at)
			VALUES (21, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record managed databases migration: %w", err)
		}
	}
	var managementTokensApplied int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 22`).Scan(&managementTokensApplied); err != nil {
		return fmt.Errorf("check management tokens migration: %w", err)
	}
	if managementTokensApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
			CREATE TABLE api_tokens_v22 (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				display_name TEXT NOT NULL, prefix TEXT NOT NULL,
				token_hash BLOB NOT NULL UNIQUE,
				application_id INTEGER REFERENCES applications(id) ON DELETE CASCADE,
				scope TEXT NOT NULL,
				created_at TEXT NOT NULL, expires_at TEXT, last_used_at TEXT,
				CHECK ((scope = 'manage' AND application_id IS NULL) OR (scope = 'run' AND application_id IS NOT NULL))
			);
			INSERT INTO api_tokens_v22 SELECT * FROM api_tokens;
			DROP TABLE api_tokens;
			ALTER TABLE api_tokens_v22 RENAME TO api_tokens;
			CREATE INDEX idx_api_tokens_application_id ON api_tokens(application_id);
		`); err != nil {
			return fmt.Errorf("migrate management tokens: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (22, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record management tokens migration: %w", err)
		}
	}
	var localUsersApplied int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 23`).Scan(&localUsersApplied); err != nil {
		return fmt.Errorf("check local users migration: %w", err)
	}
	if localUsersApplied == 0 {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE local_users (
			username TEXT PRIMARY KEY,
			password_hash TEXT NOT NULL,
			credential_version INTEGER NOT NULL DEFAULT 1,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`); err != nil {
			return fmt.Errorf("create local users table: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (23, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record local users migration: %w", err)
		}
	}
	var usersApplied int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version=24`).Scan(&usersApplied); err != nil {
		return err
	}
	if usersApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
		 CREATE TABLE users (
		  id INTEGER PRIMARY KEY AUTOINCREMENT,
		  email TEXT UNIQUE COLLATE NOCASE,
		  legacy_username TEXT UNIQUE,
		  password_hash TEXT NOT NULL DEFAULT '',
		  credential_version INTEGER NOT NULL DEFAULT 1,
		  created_at TEXT NOT NULL,
		  updated_at TEXT NOT NULL,
		  CHECK(email IS NOT NULL OR legacy_username IS NOT NULL)
		 );
		 INSERT INTO users(legacy_username,password_hash,credential_version,created_at,updated_at)
		 SELECT username,password_hash,credential_version,created_at,updated_at FROM local_users;
		 INSERT INTO users(email,created_at,updated_at)
		 SELECT email,created_at,created_at FROM authorized_emails;
		 CREATE TRIGGER users_keep_last BEFORE DELETE ON users
		 WHEN (SELECT COUNT(*) FROM users) <= 1
		 BEGIN SELECT RAISE(ABORT, 'last user cannot be deleted'); END;
		`); err != nil {
			return fmt.Errorf("migrate unified users: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES(24,?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	var proxySettingsApplied int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 25`).Scan(&proxySettingsApplied); err != nil {
		return err
	}
	if proxySettingsApplied == 0 {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE proxy_settings (
   scope INTEGER PRIMARY KEY,
   application_id INTEGER UNIQUE REFERENCES applications(id) ON DELETE CASCADE,
   settings TEXT NOT NULL,
   CHECK ((scope = 0 AND application_id IS NULL) OR (scope > 0 AND scope = application_id AND application_id IS NOT NULL))
  )`); err != nil {
			return fmt.Errorf("create proxy settings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(25,?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	var oauthApplied int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 26`).Scan(&oauthApplied); err != nil {
		return fmt.Errorf("check OAuth migration: %w", err)
	}
	if oauthApplied == 0 {
		if _, err := tx.ExecContext(ctx, `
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
				scope TEXT NOT NULL,
				application_id INTEGER REFERENCES applications (id) ON DELETE CASCADE,
				access_token_id INTEGER NOT NULL UNIQUE REFERENCES api_tokens (id) ON DELETE CASCADE,
				refresh_token_hash BLOB NOT NULL UNIQUE,
				previous_refresh_token_hash BLOB,
				rotated_at TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				refresh_idle_expires_at TEXT NOT NULL,
				absolute_expires_at TEXT NOT NULL,
				CHECK ((scope = 'manage' AND application_id IS NULL) OR (scope = 'run' AND application_id IS NOT NULL))
			);
			CREATE INDEX idx_oauth_grants_client_id ON oauth_grants (client_id);
			CREATE TABLE oauth_superseded_refresh_tokens (
				refresh_token_hash BLOB PRIMARY KEY,
				grant_id INTEGER NOT NULL REFERENCES oauth_grants (id) ON DELETE CASCADE,
				superseded_at TEXT NOT NULL
			);
			CREATE INDEX idx_oauth_superseded_refresh_tokens_grant_id ON oauth_superseded_refresh_tokens (grant_id);
		`); err != nil {
			return fmt.Errorf("create OAuth tables: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (26, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record OAuth migration: %w", err)
		}
	}
	var serviceVolumesApplied int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 27`).Scan(&serviceVolumesApplied); err != nil {
		return err
	}
	if serviceVolumesApplied == 0 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE service_deletion_intents ADD COLUMN volumes TEXT`); err != nil {
			return fmt.Errorf("migrate service deletion volumes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (27, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	var registryRetentionKeepApplied int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 28`).Scan(&registryRetentionKeepApplied); err != nil {
		return err
	}
	if registryRetentionKeepApplied == 0 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE redlaunch_settings ADD COLUMN registry_retention_keep INTEGER NOT NULL DEFAULT 2`); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				return fmt.Errorf("add registry retention keep: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (28, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	var managedDatabaseProvidersApplied int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 29`).Scan(&managedDatabaseProvidersApplied); err != nil {
		return err
	}
	if managedDatabaseProvidersApplied == 0 {
		// Existing rows were created for the Postgres cluster, which is the
		// column default. MariaDB and MySQL record their container version in
		// managed_database_engines when first provisioned.
		for _, table := range []string{"managed_databases", "managed_database_users"} {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN provider TEXT NOT NULL DEFAULT 'postgres'`); err != nil {
				if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
					return fmt.Errorf("add %s provider: %w", table, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS managed_database_engines (
				provider TEXT PRIMARY KEY CHECK (provider IN ('mariadb', 'mysql')),
				version TEXT NOT NULL,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			)`); err != nil {
			return fmt.Errorf("create managed database engines table: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (29, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}

func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		// Prefer the typed result code over message text. 19 is
		// SQLITE_CONSTRAINT and 2067 is SQLITE_CONSTRAINT_UNIQUE; mask the
		// primary code so other extended constraint codes also match.
		if code := sqliteErr.Code(); code == 19 || code == 2067 || code&0xFF == 19 {
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}
