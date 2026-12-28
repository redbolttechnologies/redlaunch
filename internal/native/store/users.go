package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	sqlite "modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"

	"redlaunch/internal/application"
)

// CreateUser adds a sign-in account with an already hashed password.
func (s *Store) CreateUser(ctx context.Context, email, hash string) (application.UserAccount, error) {
	email, err := application.ValidateEmail(email)
	if err != nil {
		return application.UserAccount{}, err
	}
	if hash == "" {
		return application.UserAccount{}, errors.New("password hash is required")
	}
	now := timestamp()
	result, err := s.db.ExecContext(ctx, `INSERT INTO users (email, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?)`, email, hash, now, now)
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlitelib.SQLITE_CONSTRAINT_UNIQUE {
		return application.UserAccount{}, application.ErrUserExists
	}
	if err != nil {
		return application.UserAccount{}, fmt.Errorf("create user: %w", err)
	}
	id, err := result.LastInsertId()
	return application.UserAccount{ID: id, Email: email, HasPassword: true, CreatedAt: now}, err
}

const selectCredentials = `SELECT id, email, password_hash, credential_version FROM users `

func scanCredentials(row *sql.Row) (application.LocalUser, error) {
	var user application.LocalUser
	err := row.Scan(&user.ID, &user.Email, &user.PasswordHash, &user.CredentialVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return application.LocalUser{}, application.ErrUserNotFound
	}
	if err != nil {
		return application.LocalUser{}, fmt.Errorf("read user credentials: %w", err)
	}
	return user, nil
}

// GetLocalUser returns the credentials of the account with an email address.
func (s *Store) GetLocalUser(ctx context.Context, email string) (application.LocalUser, error) {
	return scanCredentials(s.db.QueryRowContext(ctx, selectCredentials+`WHERE email = ?`, strings.ToLower(strings.TrimSpace(email))))
}

// GetUserByID returns the credentials used to validate an existing session.
func (s *Store) GetUserByID(ctx context.Context, id int64) (application.LocalUser, error) {
	return scanCredentials(s.db.QueryRowContext(ctx, selectCredentials+`WHERE id = ?`, id))
}

// IsAuthorizedEmail reports whether a Google account may sign in. Every user
// account is authorized.
func (s *Store) IsAuthorizedEmail(ctx context.Context, email string) (bool, error) {
	_, err := s.GetLocalUser(ctx, email)
	if errors.Is(err, application.ErrUserNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ChangeUserPassword replaces a password and revokes the account's sessions.
func (s *Store) ChangeUserPassword(ctx context.Context, id int64, hash string) error {
	if hash == "" {
		return errors.New("password hash is required")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash = ?, credential_version = credential_version + 1, updated_at = ? WHERE id = ?`, hash, timestamp(), id)
	if err != nil {
		return fmt.Errorf("change password: %w", err)
	}
	changed, err := result.RowsAffected()
	if err == nil && changed == 0 {
		return application.ErrUserNotFound
	}
	return err
}

// ListUsers returns the account details that are safe to display.
func (s *Store) ListUsers(ctx context.Context) ([]application.UserAccount, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, email, created_at FROM users ORDER BY email`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	var users []application.UserAccount
	for rows.Next() {
		user := application.UserAccount{HasPassword: true}
		if err := rows.Scan(&user.ID, &user.Email, &user.CreatedAt); err != nil {
			return nil, fmt.Errorf("read user: %w", err)
		}
		users = append(users, user)
	}
	return users, rows.Err()
}

// DeleteUser removes an account but never the last one. The count and the
// deletion are one statement, so concurrent requests cannot remove both of the
// final two accounts.
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ? AND (SELECT COUNT(*) FROM users) > 1`, id)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if deleted, err := result.RowsAffected(); err != nil || deleted > 0 {
		return err
	}
	if _, err := s.GetUserByID(ctx, id); err != nil {
		return err
	}
	return application.ErrLastUser
}

// AssignUserEmail exists for accounts created before email sign-in, which
// Redlaunch Native never had.
func (s *Store) AssignUserEmail(context.Context, int64, string) error {
	return application.ErrUserNotFound
}
