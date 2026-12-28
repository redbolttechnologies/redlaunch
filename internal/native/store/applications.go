package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrApplicationNotFound means no application has the name.
	ErrApplicationNotFound = errors.New("application not found")
	// ErrApplicationExists means the name is already used.
	ErrApplicationExists = errors.New("application already exists")
)

// Application is one managed application.
type Application struct {
	ID   int64
	Name string
	// Type is "service" or "static".
	Type string
	// Command is the start command of a service, as entered.
	Command string
	// Runtime and Line select an installed runtime, or are empty.
	Runtime string
	Line    string
	// Port is the application's address on localhost.
	Port int
	// Fallback serves index.html of a static site for unknown paths.
	Fallback  bool
	CreatedAt time.Time
	// ChangedAt is the last change that takes effect with a restart.
	ChangedAt time.Time
}

const selectApplications = `SELECT id, name, type, command, COALESCE(runtime, ''), COALESCE(line, ''), port, fallback, created_at, changed_at FROM applications`

// Applications returns every application by name.
func (s *Store) Applications(ctx context.Context) ([]Application, error) {
	rows, err := s.db.QueryContext(ctx, selectApplications+` ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list applications: %w", err)
	}
	defer rows.Close()
	var applications []Application
	for rows.Next() {
		application, err := scanApplication(rows)
		if err != nil {
			return nil, err
		}
		applications = append(applications, application)
	}
	return applications, rows.Err()
}

// Application returns one application by name.
func (s *Store) Application(ctx context.Context, name string) (Application, error) {
	application, err := scanApplication(s.db.QueryRowContext(ctx, selectApplications+` WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Application{}, ErrApplicationNotFound
	}
	return application, err
}

func scanApplication(row interface{ Scan(...any) error }) (Application, error) {
	var a Application
	var createdAt, changedAt string
	if err := row.Scan(&a.ID, &a.Name, &a.Type, &a.Command, &a.Runtime, &a.Line, &a.Port, &a.Fallback, &createdAt, &changedAt); err != nil {
		return Application{}, fmt.Errorf("read application: %w", err)
	}
	a.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	a.ChangedAt, _ = time.Parse(time.RFC3339Nano, changedAt)
	return a, nil
}

// CreateApplication saves a new application and returns it with its ID.
func (s *Store) CreateApplication(ctx context.Context, a Application) (Application, error) {
	now := timestamp()
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO applications (name, type, command, runtime, line, port, fallback, created_at, changed_at)
		VALUES (?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?) ON CONFLICT (name) DO NOTHING`,
		a.Name, a.Type, a.Command, a.Runtime, a.Line, a.Port, a.Fallback, now, now)
	if err != nil {
		return Application{}, fmt.Errorf("create application: %w", err)
	}
	if created, err := result.RowsAffected(); err != nil || created == 0 {
		return Application{}, errors.Join(ErrApplicationExists, err)
	}
	return s.Application(ctx, a.Name)
}

// UpdateApplication saves the settings that can change after creation.
func (s *Store) UpdateApplication(ctx context.Context, a Application) error {
	return s.changeApplication(ctx, `UPDATE applications SET command = ?, runtime = NULLIF(?, ''), line = NULLIF(?, ''), fallback = ?, changed_at = ? WHERE id = ?`,
		a.Command, a.Runtime, a.Line, a.Fallback, timestamp(), a.ID)
}

// TouchApplication records a change that takes effect with a restart.
func (s *Store) TouchApplication(ctx context.Context, id int64) error {
	return s.changeApplication(ctx, `UPDATE applications SET changed_at = ? WHERE id = ?`, timestamp(), id)
}

// DeleteApplication removes an application.
func (s *Store) DeleteApplication(ctx context.Context, id int64) error {
	return s.changeApplication(ctx, `DELETE FROM applications WHERE id = ?`, id)
}

func (s *Store) changeApplication(ctx context.Context, query string, args ...any) error {
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("change application: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return errors.Join(ErrApplicationNotFound, err)
	}
	return nil
}

// RuntimeApplications returns the names of the applications that use a version
// line.
func (s *Store) RuntimeApplications(ctx context.Context, runtime, line string) ([]string, error) {
	applications, err := s.Applications(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, a := range applications {
		if a.Runtime == runtime && a.Line == line {
			names = append(names, a.Name)
		}
	}
	return names, nil
}
