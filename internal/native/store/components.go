package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ComponentState returns "installing", "installed", or an empty string for a
// component that Redlaunch Native never installed.
func (s *Store) ComponentState(ctx context.Context, name string) (string, error) {
	var state string
	err := s.db.QueryRowContext(ctx, `SELECT state FROM components WHERE name = ?`, name).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read component state: %w", err)
	}
	return state, nil
}

// SetComponentState records the installation state of a component.
func (s *Store) SetComponentState(ctx context.Context, name, state string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO components (name, state, updated_at) VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET state = excluded.state, updated_at = excluded.updated_at`, name, state, timestamp())
	if err != nil {
		return fmt.Errorf("save component state: %w", err)
	}
	return nil
}

// PanelDomain returns the hostname that publishes the panel, or an empty string.
func (s *Store) PanelDomain(ctx context.Context) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM panel_domain WHERE id = 1`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read panel domain: %w", err)
	}
	return name, nil
}

// SetPanelDomain saves the panel hostname. An empty name removes it.
func (s *Store) SetPanelDomain(ctx context.Context, name string) error {
	var err error
	if name == "" {
		_, err = s.db.ExecContext(ctx, `DELETE FROM panel_domain`)
	} else {
		_, err = s.db.ExecContext(ctx, `INSERT INTO panel_domain (id, name) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET name = excluded.name`, name)
	}
	if err != nil {
		return fmt.Errorf("save panel domain: %w", err)
	}
	return nil
}
