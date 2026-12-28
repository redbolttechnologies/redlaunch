package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/oauth/oauthstore"
)

// SSHKey is the public half of a key that can sign in as an application's user.
type SSHKey struct {
	ID            int64
	ApplicationID int64
	Name          string
	PublicKey     string
	Fingerprint   string
	CreatedAt     time.Time
}

// SSHKeys returns the keys of an application, oldest first.
func (s *Store) SSHKeys(ctx context.Context, applicationID int64) ([]SSHKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, application_id, name, public_key, fingerprint, created_at FROM ssh_keys WHERE application_id = ? ORDER BY id`, applicationID)
	if err != nil {
		return nil, fmt.Errorf("list SSH keys: %w", err)
	}
	defer rows.Close()
	var keys []SSHKey
	for rows.Next() {
		var key SSHKey
		var createdAt string
		if err := rows.Scan(&key.ID, &key.ApplicationID, &key.Name, &key.PublicKey, &key.Fingerprint, &createdAt); err != nil {
			return nil, fmt.Errorf("read SSH key: %w", err)
		}
		key.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// CreateSSHKey saves a key and returns it with its ID.
func (s *Store) CreateSSHKey(ctx context.Context, key SSHKey) (SSHKey, error) {
	key.CreatedAt = time.Now().UTC()
	result, err := s.db.ExecContext(ctx, `INSERT INTO ssh_keys (application_id, name, public_key, fingerprint, created_at) VALUES (?, ?, ?, ?, ?)`,
		key.ApplicationID, key.Name, key.PublicKey, key.Fingerprint, key.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		return SSHKey{}, fmt.Errorf("create SSH key: %w", err)
	}
	key.ID, err = result.LastInsertId()
	return key, err
}

// DeleteSSHKey removes a key of an application.
func (s *Store) DeleteSSHKey(ctx context.Context, applicationID, id int64) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM ssh_keys WHERE application_id = ? AND id = ?`, applicationID, id)
	if err != nil {
		return fmt.Errorf("delete SSH key: %w", err)
	}
	if deleted, err := result.RowsAffected(); err != nil || deleted == 0 {
		return errors.Join(application.ErrSSHKeyNotFound, err)
	}
	return nil
}

const selectTokens = `SELECT id, display_name, prefix, COALESCE(application_id, 0), scope, can_deploy, created_at, COALESCE(expires_at, ''), COALESCE(last_used_at, '') FROM api_tokens`

// ListAPITokens returns the tokens that a user created, oldest first. Access
// tokens of MCP connections and all verifiers are left out.
func (s *Store) ListAPITokens(ctx context.Context) ([]application.APIToken, error) {
	rows, err := s.db.QueryContext(ctx, selectTokens+` WHERE id NOT IN (SELECT access_token_id FROM oauth_grants) ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list API tokens: %w", err)
	}
	defer rows.Close()
	var tokens []application.APIToken
	for rows.Next() {
		token, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	return tokens, rows.Err()
}

// GetAPITokenByHash returns the token with a SHA-256 verifier.
func (s *Store) GetAPITokenByHash(ctx context.Context, hash []byte) (application.APIToken, error) {
	token, err := scanToken(s.db.QueryRowContext(ctx, selectTokens+` WHERE token_hash = ?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return application.APIToken{}, application.ErrAPITokenNotFound
	}
	return token, err
}

func scanToken(row interface{ Scan(...any) error }) (application.APIToken, error) {
	var token application.APIToken
	var createdAt, expiresAt, lastUsedAt string
	if err := row.Scan(&token.ID, &token.DisplayName, &token.Prefix, &token.ApplicationID, &token.Scope, &token.CanDeploy, &createdAt, &expiresAt, &lastUsedAt); err != nil {
		return application.APIToken{}, fmt.Errorf("read API token: %w", err)
	}
	var err error
	if token.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return application.APIToken{}, fmt.Errorf("read API token: %w", err)
	}
	for _, item := range []struct {
		value  string
		target **time.Time
	}{{expiresAt, &token.ExpiresAt}, {lastUsedAt, &token.LastUsedAt}} {
		if item.value == "" {
			continue
		}
		// An unreadable expiry must not turn into a token that never expires.
		parsed, err := time.Parse(time.RFC3339Nano, item.value)
		if err != nil {
			return application.APIToken{}, fmt.Errorf("read API token: %w", err)
		}
		*item.target = &parsed
	}
	return token, nil
}

// CreateAPIToken saves a token's description and verifier. The token itself
// must never reach the store.
func (s *Store) CreateAPIToken(ctx context.Context, token application.APIToken, hash []byte) (application.APIToken, error) {
	return insertToken(ctx, s.db, token, hash)
}

func insertToken(ctx context.Context, database oauthstore.Execer, token application.APIToken, hash []byte) (application.APIToken, error) {
	if len(hash) == 0 {
		return application.APIToken{}, application.ErrAPITokenHashMissing
	}
	optional := func(at *time.Time) any {
		if at == nil {
			return nil
		}
		return at.UTC().Format(time.RFC3339Nano)
	}
	result, err := database.ExecContext(ctx, `
		INSERT INTO api_tokens (display_name, prefix, token_hash, application_id, scope, can_deploy, created_at, expires_at, last_used_at)
		VALUES (?, ?, ?, NULLIF(?, 0), ?, ?, ?, ?, ?)`,
		token.DisplayName, token.Prefix, hash, token.ApplicationID, token.Scope, token.CanDeploy, token.CreatedAt.UTC().Format(time.RFC3339Nano), optional(token.ExpiresAt), optional(token.LastUsedAt))
	if err != nil {
		return application.APIToken{}, fmt.Errorf("create API token: %w", err)
	}
	token.ID, err = result.LastInsertId()
	return token, err
}

// TouchAPITokenLastUsed records when a token was used.
func (s *Store) TouchAPITokenLastUsed(ctx context.Context, id int64, at time.Time) error {
	return s.changeToken(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, at.UTC().Format(time.RFC3339Nano), id)
}

// DeleteAPIToken removes a token.
func (s *Store) DeleteAPIToken(ctx context.Context, id int64) error {
	return s.changeToken(ctx, `DELETE FROM api_tokens WHERE id = ?`, id)
}

func (s *Store) changeToken(ctx context.Context, query string, args ...any) error {
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("change API token: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return errors.Join(application.ErrAPITokenNotFound, err)
	}
	return nil
}

// TokenApplications finds the application that a token is limited to.
type TokenApplications struct{ Store *Store }

// Get returns an application by ID.
func (t TokenApplications) Get(ctx context.Context, id int64) (application.Application, error) {
	result := application.Application{ID: id}
	err := t.Store.db.QueryRowContext(ctx, `SELECT name FROM applications WHERE id = ?`, id).Scan(&result.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return application.Application{}, application.ErrNotFound
	}
	return result, err
}
