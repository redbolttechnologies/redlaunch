// Package dbengine contains the database engine knowledge that does not depend
// on where an engine runs: administrative SQL, client options, and the parsing
// of client output.
package dbengine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"redlaunch/internal/application"
)

// CleanupTimeout bounds the removal of a partly created resource.
const CleanupTimeout = 10 * time.Second

// SQL runs administrative SQL as the engine's administrator and returns its
// trimmed output without column names.
type SQL func(ctx context.Context, statement string) (string, error)

// Driver holds the administrative SQL, error classification, and connection
// strings that differ between database engines. Drivers return the application
// sentinels for the "already exists" cases and remove passwords from errors.
type Driver interface {
	UserExists(ctx context.Context, run SQL, username string) (bool, error)
	// CreateOwner creates the login that will own a new database.
	CreateOwner(ctx context.Context, run SQL, username, password string) error
	DropUser(ctx context.Context, run SQL, username string) error
	CreateUser(ctx context.Context, run SQL, username, password string) error
	SetPassword(ctx context.Context, run SQL, username, password string) error
	Grant(ctx context.Context, run SQL, database, username string) error
	Revoke(ctx context.Context, run SQL, database, username string) error
	// CreateDatabase creates the database and gives owner full access to it.
	CreateDatabase(ctx context.Context, run SQL, name, owner string) error
	// RestrictDatabase closes any default access to a newly created database.
	RestrictDatabase(ctx context.Context, run SQL, name string) error
	// DropDatabase removes the database and every access listed in grantees.
	// A database that is already gone is not an error.
	DropDatabase(ctx context.Context, run SQL, name string, grantees []string) error
	ConnectionURI(host, username, database string) string
}

// Postgres implements Driver for PostgreSQL.
type Postgres struct{}

func (Postgres) UserExists(ctx context.Context, run SQL, username string) (bool, error) {
	output, err := run(ctx, "SELECT 1 FROM pg_roles WHERE rolname = "+PostgresLiteral(username))
	if err != nil {
		// Consult Postgres rather than metadata: a role may have been created externally.
		return false, fmt.Errorf("inspect managed database user: %w", Redact(err))
	}
	return strings.TrimSpace(output) == "1", nil
}

func (Postgres) CreateOwner(ctx context.Context, run SQL, username, password string) error {
	// Snapshot PUBLIC access for existing roles before removing it. New roles
	// then need explicit database access, while existing roles retain theirs.
	statement := "BEGIN; " + restrictPublicAccess + " CREATE ROLE " + PostgresIdentifier(username) +
		" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD " + PostgresLiteral(password) + "; COMMIT;"
	if _, err := run(ctx, statement); err != nil {
		if isAlreadyExists(err) {
			return application.ErrManagedDatabaseUserAlreadyExists
		}
		return fmt.Errorf("create managed database user: %w", Redact(err, password))
	}
	return nil
}

func (Postgres) DropUser(ctx context.Context, run SQL, username string) error {
	if _, err := run(ctx, "DROP ROLE "+PostgresIdentifier(username)); err != nil {
		if isNotExists(err) {
			// The role is already gone; callers still remove metadata.
			return nil
		}
		return fmt.Errorf("delete managed database user: %w", Redact(err))
	}
	return nil
}

func (Postgres) CreateUser(ctx context.Context, run SQL, username, password string) error {
	if _, err := run(ctx, "CREATE ROLE "+PostgresIdentifier(username)+" LOGIN PASSWORD "+PostgresLiteral(password)); err != nil {
		if isAlreadyExists(err) {
			return application.ErrManagedDatabaseUserAlreadyExists
		}
		return fmt.Errorf("create managed database user: %w", Redact(err, password))
	}
	return nil
}

func (Postgres) SetPassword(ctx context.Context, run SQL, username, password string) error {
	if _, err := run(ctx, "ALTER ROLE "+PostgresIdentifier(username)+" WITH PASSWORD "+PostgresLiteral(password)); err != nil {
		return fmt.Errorf("update managed database password: %w", Redact(err, password))
	}
	return nil
}

func (Postgres) Grant(ctx context.Context, run SQL, database, username string) error {
	if _, err := run(ctx, "GRANT ALL PRIVILEGES ON DATABASE "+PostgresIdentifier(database)+" TO "+PostgresIdentifier(username)); err != nil {
		return fmt.Errorf("grant managed database access: %w", Redact(err))
	}
	return nil
}

func (Postgres) Revoke(ctx context.Context, run SQL, database, username string) error {
	if _, err := run(ctx, "REVOKE ALL PRIVILEGES ON DATABASE "+PostgresIdentifier(database)+" FROM "+PostgresIdentifier(username)); err != nil {
		return fmt.Errorf("revoke managed database access: %w", Redact(err))
	}
	return nil
}

func (Postgres) CreateDatabase(ctx context.Context, run SQL, name, owner string) error {
	if _, err := run(ctx, "CREATE DATABASE "+PostgresIdentifier(name)+" OWNER "+PostgresIdentifier(owner)); err != nil {
		if isAlreadyExists(err) {
			return application.ErrManagedDatabaseAlreadyExists
		}
		return fmt.Errorf("create managed database: %w", Redact(err))
	}
	return nil
}

func (Postgres) RestrictDatabase(ctx context.Context, run SQL, name string) error {
	// Future databases must not reopen PUBLIC access for previously created users.
	if _, err := run(ctx, "REVOKE CONNECT, TEMPORARY ON DATABASE "+PostgresIdentifier(name)+" FROM PUBLIC"); err != nil {
		return fmt.Errorf("restrict managed database access: %w", Redact(err))
	}
	return nil
}

func (Postgres) DropDatabase(ctx context.Context, run SQL, name string, _ []string) error {
	if _, err := run(ctx, "DROP DATABASE "+PostgresIdentifier(name)); err != nil {
		if isNotExists(err) {
			// The live database is already gone; callers still remove metadata.
			return nil
		}
		return fmt.Errorf("drop managed database: %w", Redact(err))
	}
	return nil
}

func (Postgres) ConnectionURI(host, username, database string) string {
	connection := url.URL{
		Scheme: "postgresql",
		User:   url.UserPassword(username, "PASSWORD"),
		Host:   host + ":5432",
		Path:   "/" + database,
	}
	return connection.String()
}

// MySQL implements Driver for MariaDB and MySQL. Logins are always 'name'@'%',
// so what can connect is decided by the addresses the engine listens on. The
// root account must be limited to localhost.
type MySQL struct{}

const mysqlLoginHost = "'%'"

// MySQLIdentifier quotes a name for MariaDB and MySQL.
func MySQLIdentifier(value string) string {
	return "`" + strings.ReplaceAll(value, "`", "``") + "`"
}

// MySQLLiteral quotes a string for MariaDB and MySQL.
func MySQLLiteral(value string) string {
	return `'` + strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), `'`, `''`) + `'`
}

func mysqlLogin(username string) string {
	return MySQLLiteral(username) + "@" + mysqlLoginHost
}

// mysqlGrantTarget quotes a database name for GRANT and REVOKE. There
// "_" and "%" are wildcards unless escaped, so an unescaped "shop_db" would
// also grant access to "shopXdb".
func mysqlGrantTarget(database string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(database, `\`, `\\`), "_", `\_`)
	return MySQLIdentifier(escaped) + ".*"
}

func isMySQLAlreadyExists(err error) bool {
	lowered := strings.ToLower(err.Error())
	return strings.Contains(lowered, "database exists") || strings.Contains(lowered, "already exists") ||
		strings.Contains(lowered, "operation create user failed")
}

func (MySQL) UserExists(ctx context.Context, run SQL, username string) (bool, error) {
	output, err := run(ctx, "SELECT 1 FROM mysql.user WHERE User = "+MySQLLiteral(username)+" AND Host = "+mysqlLoginHost+" LIMIT 1")
	if err != nil {
		return false, fmt.Errorf("inspect managed database user: %w", Redact(err))
	}
	return strings.TrimSpace(output) == "1", nil
}

func (d MySQL) CreateOwner(ctx context.Context, run SQL, username, password string) error {
	return d.CreateUser(ctx, run, username, password)
}

func (MySQL) DropUser(ctx context.Context, run SQL, username string) error {
	if _, err := run(ctx, "DROP USER IF EXISTS "+mysqlLogin(username)); err != nil {
		return fmt.Errorf("delete managed database user: %w", Redact(err))
	}
	return nil
}

func (MySQL) CreateUser(ctx context.Context, run SQL, username, password string) error {
	if _, err := run(ctx, "CREATE USER "+mysqlLogin(username)+" IDENTIFIED BY "+MySQLLiteral(password)); err != nil {
		if isMySQLAlreadyExists(err) {
			return application.ErrManagedDatabaseUserAlreadyExists
		}
		return fmt.Errorf("create managed database user: %w", Redact(err, password))
	}
	return nil
}

func (MySQL) SetPassword(ctx context.Context, run SQL, username, password string) error {
	if _, err := run(ctx, "ALTER USER "+mysqlLogin(username)+" IDENTIFIED BY "+MySQLLiteral(password)); err != nil {
		return fmt.Errorf("update managed database password: %w", Redact(err, password))
	}
	return nil
}

func (MySQL) Grant(ctx context.Context, run SQL, database, username string) error {
	if _, err := run(ctx, "GRANT ALL PRIVILEGES ON "+mysqlGrantTarget(database)+" TO "+mysqlLogin(username)); err != nil {
		return fmt.Errorf("grant managed database access: %w", Redact(err))
	}
	return nil
}

func (MySQL) Revoke(ctx context.Context, run SQL, database, username string) error {
	if _, err := run(ctx, "REVOKE ALL PRIVILEGES ON "+mysqlGrantTarget(database)+" FROM "+mysqlLogin(username)); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such grant") {
			return nil
		}
		return fmt.Errorf("revoke managed database access: %w", Redact(err))
	}
	return nil
}

func (d MySQL) CreateDatabase(ctx context.Context, run SQL, name, owner string) error {
	if _, err := run(ctx, "CREATE DATABASE "+MySQLIdentifier(name)); err != nil {
		if isMySQLAlreadyExists(err) {
			return application.ErrManagedDatabaseAlreadyExists
		}
		return fmt.Errorf("create managed database: %w", Redact(err))
	}
	if err := d.Grant(ctx, run, name, owner); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CleanupTimeout)
		defer cancel()
		_, _ = run(cleanupCtx, "DROP DATABASE IF EXISTS "+MySQLIdentifier(name))
		return err
	}
	return nil
}

func (MySQL) RestrictDatabase(context.Context, SQL, string) error {
	// New MySQL and MariaDB databases are closed by default.
	return nil
}

func (d MySQL) DropDatabase(ctx context.Context, run SQL, name string, grantees []string) error {
	if _, err := run(ctx, "DROP DATABASE IF EXISTS "+MySQLIdentifier(name)); err != nil {
		return fmt.Errorf("drop managed database: %w", Redact(err))
	}
	// Privileges outlive DROP DATABASE and would apply to a database later
	// created with the same name, so remove them explicitly.
	for _, grantee := range grantees {
		if err := d.Revoke(ctx, run, name, grantee); err != nil {
			return err
		}
	}
	return nil
}

func (MySQL) ConnectionURI(host, username, database string) string {
	// MariaDB and MySQL clients both accept the mysql:// scheme.
	connection := url.URL{
		Scheme: "mysql",
		User:   url.UserPassword(username, "PASSWORD"),
		Host:   host + ":3306",
		Path:   "/" + database,
	}
	return connection.String()
}

// PostgreSQL privileges are additive: revoking a privilege from one role cannot
// override PUBLIC. Preserve the legacy grants for existing roles, then remove
// PUBLIC CONNECT/TEMPORARY on every connectable database (including template1).
// This runs in the same transaction as role creation.
const restrictPublicAccess = `DO $redlaunch$
DECLARE db record; privilege record; existing_role record;
BEGIN
  FOR db IN SELECT datname, datacl, datdba FROM pg_database WHERE datallowconn LOOP
    FOR privilege IN SELECT privilege_type FROM aclexplode(COALESCE(db.datacl, acldefault('d', db.datdba)))
      WHERE grantee = 0 AND privilege_type IN ('CONNECT', 'TEMPORARY') LOOP
      FOR existing_role IN SELECT rolname FROM pg_roles WHERE NOT rolsuper LOOP
        EXECUTE format('GRANT %s ON DATABASE %I TO %I', privilege.privilege_type, db.datname, existing_role.rolname);
      END LOOP;
    END LOOP;
    EXECUTE format('REVOKE CONNECT, TEMPORARY ON DATABASE %I FROM PUBLIC', db.datname);
  END LOOP;
END;
$redlaunch$;`

// PostgresIdentifier quotes a name for PostgreSQL.
func PostgresIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

// PostgresLiteral quotes a string for PostgreSQL.
func PostgresLiteral(value string) string {
	return `'` + strings.ReplaceAll(value, `'`, `''`) + `'`
}

// Redact strips credential values from runner diagnostics so
// passwords never reach logs or HTTP responses.
func Redact(err error, values ...string) error {
	if err == nil {
		return nil
	}
	detail := err.Error()
	for _, value := range values {
		if value != "" {
			detail = strings.ReplaceAll(detail, value, "[REDACTED]")
		}
	}
	return errors.New(detail)
}

func isAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	lowered := strings.ToLower(err.Error())
	return strings.Contains(lowered, "already exists")
}

func isNotExists(err error) bool {
	if err == nil {
		return false
	}
	lowered := strings.ToLower(err.Error())
	return strings.Contains(lowered, "does not exist") || strings.Contains(lowered, "not exist")
}
