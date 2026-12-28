package store

import (
	"context"
	"encoding/json"
	"fmt"

	"redlaunch/internal/application"
)

// Route publishes an application at a hostname and path.
type Route struct {
	ID            int64
	ApplicationID int64
	Host          string
	// Path is the public path prefix. The application sees ServicePath instead.
	Path        string
	ServicePath string
	// Port is the application's port. It is not stored with the route.
	Port int
}

// Routes returns the routes of every application.
func (s *Store) Routes(ctx context.Context) ([]Route, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT routes.id, application_id, host, path, service_path, port
		FROM routes JOIN applications ON applications.id = application_id ORDER BY host, path`)
	if err != nil {
		return nil, fmt.Errorf("list routes: %w", err)
	}
	defer rows.Close()
	var routes []Route
	for rows.Next() {
		var route Route
		if err := rows.Scan(&route.ID, &route.ApplicationID, &route.Host, &route.Path, &route.ServicePath, &route.Port); err != nil {
			return nil, fmt.Errorf("read route: %w", err)
		}
		routes = append(routes, route)
	}
	return routes, rows.Err()
}

// SaveRoute adds a route, or changes the one with the same ID.
func (s *Store) SaveRoute(ctx context.Context, route Route) error {
	query, args := `INSERT INTO routes (host, path, service_path, application_id) VALUES (?, ?, ?, ?)`, []any{route.Host, route.Path, route.ServicePath, route.ApplicationID}
	if route.ID != 0 {
		query = `UPDATE routes SET host = ?, path = ?, service_path = ? WHERE application_id = ? AND id = ?`
		args = append(args, route.ID)
	}
	if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("save route: %w", err)
	}
	return nil
}

// DeleteRoute removes one route.
func (s *Store) DeleteRoute(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM routes WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete route: %w", err)
	}
	return nil
}

// DeleteRoutes removes every route of an application.
func (s *Store) DeleteRoutes(ctx context.Context, applicationID int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM routes WHERE application_id = ?`, applicationID); err != nil {
		return fmt.Errorf("delete routes: %w", err)
	}
	return nil
}

// ProxySettings returns the saved settings by application ID. ID 0 holds the
// server's defaults.
func (s *Store) ProxySettings(ctx context.Context) (map[int64]application.ProxySettings, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(application_id, 0), settings FROM proxy_settings`)
	if err != nil {
		return nil, fmt.Errorf("list proxy settings: %w", err)
	}
	defer rows.Close()
	result := map[int64]application.ProxySettings{}
	for rows.Next() {
		var id int64
		var encoded string
		if err := rows.Scan(&id, &encoded); err != nil {
			return nil, fmt.Errorf("read proxy settings: %w", err)
		}
		var settings application.ProxySettings
		if err := json.Unmarshal([]byte(encoded), &settings); err != nil {
			return nil, fmt.Errorf("read proxy settings: %w", err)
		}
		result[id] = settings
	}
	return result, rows.Err()
}

// SaveProxySettings replaces the settings of an application. ID 0 means the
// server's defaults.
func (s *Store) SaveProxySettings(ctx context.Context, applicationID int64, settings application.ProxySettings) error {
	encoded, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("encode proxy settings: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("save proxy settings: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_settings WHERE COALESCE(application_id, 0) = ?`, applicationID); err != nil {
		return fmt.Errorf("replace proxy settings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO proxy_settings (application_id, settings) VALUES (NULLIF(?, 0), ?)`, applicationID, string(encoded)); err != nil {
		return fmt.Errorf("save proxy settings: %w", err)
	}
	return tx.Commit()
}
