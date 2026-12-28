package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"redlaunch/internal/application"
)

const (
	EngineInstalling = "installing"
	EngineInstalled  = "installed"
)

// DatabaseEngine is an engine that Redlaunch Native installs.
type DatabaseEngine struct {
	Provider string
	Major    string
	// State is "installing" until the installation has succeeded.
	State string
	// Version and Available are package versions.
	Version   string
	Available string
	CheckedAt time.Time
}

// DatabaseEngines returns the engines by provider name.
func (s *Store) DatabaseEngines(ctx context.Context) ([]DatabaseEngine, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT provider, major, state, version, available, checked_at FROM database_engines ORDER BY provider`)
	if err != nil {
		return nil, fmt.Errorf("list database engines: %w", err)
	}
	defer rows.Close()
	var engines []DatabaseEngine
	for rows.Next() {
		var engine DatabaseEngine
		var checkedAt string
		if err := rows.Scan(&engine.Provider, &engine.Major, &engine.State, &engine.Version, &engine.Available, &checkedAt); err != nil {
			return nil, fmt.Errorf("read database engine: %w", err)
		}
		engine.CheckedAt, _ = time.Parse(time.RFC3339Nano, checkedAt)
		engines = append(engines, engine)
	}
	return engines, rows.Err()
}

// SaveDatabaseEngine creates or replaces an engine's record.
func (s *Store) SaveDatabaseEngine(ctx context.Context, engine DatabaseEngine) error {
	checkedAt := ""
	if !engine.CheckedAt.IsZero() {
		checkedAt = engine.CheckedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO database_engines (provider, major, state, version, available, checked_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (provider) DO UPDATE SET major = excluded.major, state = excluded.state, version = excluded.version,
			available = excluded.available, checked_at = excluded.checked_at`,
		engine.Provider, engine.Major, engine.State, engine.Version, engine.Available, checkedAt)
	if err != nil {
		return fmt.Errorf("save database engine: %w", err)
	}
	return nil
}

// DeleteDatabaseEngine removes an engine and its users. It fails while the
// engine has databases.
func (s *Store) DeleteDatabaseEngine(ctx context.Context, provider string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM database_engines WHERE provider = ?`, provider); err != nil {
		return fmt.Errorf("delete database engine: %w", err)
	}
	return nil
}

const selectDatabases = `SELECT id, name, owner, provider, created_at FROM databases`

// Databases returns every managed database by name.
func (s *Store) Databases(ctx context.Context) ([]application.ManagedDatabase, error) {
	rows, err := s.db.QueryContext(ctx, selectDatabases+` ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	defer rows.Close()
	var databases []application.ManagedDatabase
	for rows.Next() {
		database, err := scanDatabase(rows)
		if err != nil {
			return nil, err
		}
		databases = append(databases, database)
	}
	return databases, rows.Err()
}

// Database returns a managed database.
func (s *Store) Database(ctx context.Context, name string) (application.ManagedDatabase, error) {
	return scanDatabase(s.db.QueryRowContext(ctx, selectDatabases+` WHERE name = ?`, name))
}

// DatabaseByID returns a managed database.
func (s *Store) DatabaseByID(ctx context.Context, id int64) (application.ManagedDatabase, error) {
	return scanDatabase(s.db.QueryRowContext(ctx, selectDatabases+` WHERE id = ?`, id))
}

func scanDatabase(row interface{ Scan(...any) error }) (application.ManagedDatabase, error) {
	var database application.ManagedDatabase
	var createdAt string
	err := row.Scan(&database.ID, &database.Name, &database.Owner, &database.Provider, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return application.ManagedDatabase{}, application.ErrManagedDatabaseNotFound
	}
	if err != nil {
		return application.ManagedDatabase{}, fmt.Errorf("read database: %w", err)
	}
	database.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	return database, nil
}

// CreateDatabase saves a database, and its owner when that user is new.
func (s *Store) CreateDatabase(ctx context.Context, database application.ManagedDatabase, newOwner bool) (application.ManagedDatabase, error) {
	database.CreatedAt = time.Now().UTC()
	createdAt := database.CreatedAt.Format(time.RFC3339Nano)
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if newOwner {
			if _, err := tx.ExecContext(ctx, `INSERT INTO database_users (username, provider, created_at) VALUES (?, ?, ?)`, database.Owner, database.Provider, createdAt); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO databases (name, owner, provider, created_at) VALUES (?, ?, ?, ?)`, database.Name, database.Owner, database.Provider, createdAt)
		if err != nil {
			return err
		}
		database.ID, err = result.LastInsertId()
		return err
	})
	if err != nil {
		return application.ManagedDatabase{}, fmt.Errorf("create database: %w", err)
	}
	return database, nil
}

// DeleteDatabase removes a database with its grants and backup schedule.
func (s *Store) DeleteDatabase(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM databases WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete database: %w", err)
	}
	return nil
}

// DatabaseUsers returns the users with the databases they were granted. Owned
// databases are not included.
func (s *Store) DatabaseUsers(ctx context.Context) ([]application.ManagedDatabaseUserDetail, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT u.username, u.provider, u.created_at, COALESCE(d.name, '')
		FROM database_users u
		LEFT JOIN database_grants g ON g.username = u.username
		LEFT JOIN databases d ON d.id = g.database_id
		ORDER BY u.username, d.name`)
	if err != nil {
		return nil, fmt.Errorf("list database users: %w", err)
	}
	defer rows.Close()
	var users []application.ManagedDatabaseUserDetail
	for rows.Next() {
		var user application.ManagedDatabaseUser
		var createdAt, database string
		if err := rows.Scan(&user.Username, &user.Provider, &createdAt, &database); err != nil {
			return nil, fmt.Errorf("read database user: %w", err)
		}
		user.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		if len(users) == 0 || users[len(users)-1].User.Username != user.Username {
			users = append(users, application.ManagedDatabaseUserDetail{User: user})
		}
		if database != "" {
			last := &users[len(users)-1]
			last.Databases = append(last.Databases, database)
		}
	}
	return users, rows.Err()
}

// CreateDatabaseUser saves a user with access to some databases of its engine.
func (s *Store) CreateDatabaseUser(ctx context.Context, username, provider string, databases []string) error {
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO database_users (username, provider, created_at) VALUES (?, ?, ?)`, username, provider, timestamp()); err != nil {
			return err
		}
		return grantDatabases(ctx, tx, username, databases)
	})
	if err != nil {
		return fmt.Errorf("create database user: %w", err)
	}
	return nil
}

// SetDatabaseGrants replaces the databases a user was granted.
func (s *Store) SetDatabaseGrants(ctx context.Context, username string, databases []string) error {
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM database_grants WHERE username = ?`, username); err != nil {
			return err
		}
		return grantDatabases(ctx, tx, username, databases)
	})
	if err != nil {
		return fmt.Errorf("save database access: %w", err)
	}
	return nil
}

func grantDatabases(ctx context.Context, tx *sql.Tx, username string, databases []string) error {
	for _, name := range databases {
		result, err := tx.ExecContext(ctx, `
			INSERT INTO database_grants (database_id, username)
			SELECT d.id, u.username FROM databases d JOIN database_users u ON u.provider = d.provider WHERE d.name = ? AND u.username = ?`, name, username)
		if err != nil {
			return err
		}
		if inserted, err := result.RowsAffected(); err != nil || inserted != 1 {
			return errors.Join(application.ErrManagedDatabaseNotFound, err)
		}
	}
	return nil
}

// DeleteDatabaseUser removes a user. It fails while the user owns a database.
func (s *Store) DeleteDatabaseUser(ctx context.Context, username string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM database_users WHERE username = ?`, username); err != nil {
		if strings.Contains(err.Error(), "FOREIGN KEY") {
			return application.ErrManagedDatabaseUserOwnsDatabase
		}
		return fmt.Errorf("delete database user: %w", err)
	}
	return nil
}

// BackupSchedules returns the saved schedules by database ID.
func (s *Store) BackupSchedules(ctx context.Context) (map[int64]application.BackupSchedule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT database_id, enabled, type, hour, minute, weekday, retention_days, last_at, last_status, last_size FROM backup_schedules`)
	if err != nil {
		return nil, fmt.Errorf("list backup schedules: %w", err)
	}
	defer rows.Close()
	schedules := map[int64]application.BackupSchedule{}
	for rows.Next() {
		var schedule application.BackupSchedule
		var lastAt string
		if err := rows.Scan(&schedule.ServiceID, &schedule.Enabled, &schedule.ScheduleType, &schedule.Hour, &schedule.Minute, &schedule.Weekday,
			&schedule.RetentionDays, &lastAt, &schedule.LastBackupStatus, &schedule.LastBackupSize); err != nil {
			return nil, fmt.Errorf("read backup schedule: %w", err)
		}
		schedule.LastBackupAt, _ = time.Parse(time.RFC3339Nano, lastAt)
		schedules[schedule.ServiceID] = schedule
	}
	return schedules, rows.Err()
}

// SaveBackupSchedule saves a schedule without changing the last result.
func (s *Store) SaveBackupSchedule(ctx context.Context, schedule application.BackupSchedule) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_schedules (database_id, enabled, type, hour, minute, weekday, retention_days) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (database_id) DO UPDATE SET enabled = excluded.enabled, type = excluded.type, hour = excluded.hour,
			minute = excluded.minute, weekday = excluded.weekday, retention_days = excluded.retention_days`,
		schedule.ServiceID, schedule.Enabled, schedule.ScheduleType, schedule.Hour, schedule.Minute, schedule.Weekday, schedule.RetentionDays)
	if err != nil {
		return fmt.Errorf("save backup schedule: %w", err)
	}
	return nil
}

// SaveBackupResult records the last backup attempt of a database.
func (s *Store) SaveBackupResult(ctx context.Context, databaseID int64, at time.Time, status string, size int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_schedules (database_id, enabled, type, hour, minute, weekday, retention_days, last_at, last_status, last_size)
		VALUES (?, 0, ?, ?, ?, '', ?, ?, ?, ?)
		ON CONFLICT (database_id) DO UPDATE SET last_at = excluded.last_at, last_status = excluded.last_status, last_size = excluded.last_size`,
		databaseID, application.BackupScheduleDaily, application.BackupDefaultHour, application.BackupDefaultMinute, application.BackupDefaultRetention,
		at.UTC().Format(time.RFC3339Nano), status, size)
	if err != nil {
		return fmt.Errorf("save backup result: %w", err)
	}
	return nil
}
