package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// RuntimeLine is one installed runtime version line.
type RuntimeLine struct {
	Runtime string
	Line    string
	Version string
	// Source is the address the build was downloaded from.
	Source string
	// Previous is the build kept for a rollback, or empty.
	PreviousVersion string
	PreviousSource  string
	Default         bool
	ChangedAt       time.Time
}

// RuntimeCatalog is the saved result of a release check.
type RuntimeCatalog struct {
	Runtime string
	// Lines is the encoded list of available version lines.
	Lines string
	// CheckedAt is the last successful check.
	CheckedAt   time.Time
	AttemptedAt time.Time
	Error       string
}

// RuntimeLines returns every installed version line.
func (s *Store) RuntimeLines(ctx context.Context) ([]RuntimeLine, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT runtime, line, version, source, previous_version, previous_source, is_default, changed_at
		FROM runtimes ORDER BY runtime, line`)
	if err != nil {
		return nil, fmt.Errorf("list runtimes: %w", err)
	}
	defer rows.Close()
	var lines []RuntimeLine
	for rows.Next() {
		var line RuntimeLine
		var changedAt string
		if err := rows.Scan(&line.Runtime, &line.Line, &line.Version, &line.Source, &line.PreviousVersion, &line.PreviousSource, &line.Default, &changedAt); err != nil {
			return nil, fmt.Errorf("read runtime: %w", err)
		}
		line.ChangedAt, _ = time.Parse(time.RFC3339Nano, changedAt)
		lines = append(lines, line)
	}
	return lines, rows.Err()
}

// SaveRuntimeLine records the current and previous build of a version line. It
// does not change which line is the default.
func (s *Store) SaveRuntimeLine(ctx context.Context, line RuntimeLine) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runtimes (runtime, line, version, source, previous_version, previous_source, changed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (runtime, line) DO UPDATE SET version = excluded.version, source = excluded.source,
			previous_version = excluded.previous_version, previous_source = excluded.previous_source,
			changed_at = excluded.changed_at`,
		line.Runtime, line.Line, line.Version, line.Source, line.PreviousVersion, line.PreviousSource, timestamp())
	if err != nil {
		return fmt.Errorf("save runtime: %w", err)
	}
	return nil
}

// DeleteRuntimeLine removes a version line.
func (s *Store) DeleteRuntimeLine(ctx context.Context, runtime, line string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM runtimes WHERE runtime = ? AND line = ?`, runtime, line); err != nil {
		return fmt.Errorf("delete runtime: %w", err)
	}
	return nil
}

// SetDefaultRuntime marks one line of a runtime as the server default. An empty
// line leaves the runtime without a default.
func (s *Store) SetDefaultRuntime(ctx context.Context, runtime, line string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set default runtime: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE runtimes SET is_default = 0 WHERE runtime = ?`, runtime); err != nil {
		return fmt.Errorf("clear default runtime: %w", err)
	}
	if line != "" {
		result, err := tx.ExecContext(ctx, `UPDATE runtimes SET is_default = 1 WHERE runtime = ? AND line = ?`, runtime, line)
		if err != nil {
			return fmt.Errorf("set default runtime: %w", err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			return errors.Join(errors.New("set default runtime: the version is not installed"), err)
		}
	}
	return tx.Commit()
}

// RuntimeCatalog returns the saved release check, or a zero value.
func (s *Store) RuntimeCatalog(ctx context.Context, runtime string) (RuntimeCatalog, error) {
	catalog := RuntimeCatalog{Runtime: runtime}
	var checkedAt, attemptedAt string
	err := s.db.QueryRowContext(ctx, `SELECT lines, checked_at, attempted_at, error FROM runtime_catalogs WHERE runtime = ?`, runtime).
		Scan(&catalog.Lines, &checkedAt, &attemptedAt, &catalog.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog, nil
	}
	if err != nil {
		return RuntimeCatalog{}, fmt.Errorf("read runtime releases: %w", err)
	}
	catalog.CheckedAt, _ = time.Parse(time.RFC3339Nano, checkedAt)
	catalog.AttemptedAt, _ = time.Parse(time.RFC3339Nano, attemptedAt)
	return catalog, nil
}

// SaveRuntimeCatalog replaces the saved release check.
func (s *Store) SaveRuntimeCatalog(ctx context.Context, catalog RuntimeCatalog) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runtime_catalogs (runtime, lines, checked_at, attempted_at, error) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (runtime) DO UPDATE SET lines = excluded.lines, checked_at = excluded.checked_at,
			attempted_at = excluded.attempted_at, error = excluded.error`,
		catalog.Runtime, catalog.Lines, catalog.CheckedAt.UTC().Format(time.RFC3339Nano), catalog.AttemptedAt.UTC().Format(time.RFC3339Nano), catalog.Error)
	if err != nil {
		return fmt.Errorf("save runtime releases: %w", err)
	}
	return nil
}
