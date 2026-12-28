package service

import (
	"context"
	"errors"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/compose"
	"redlaunch/internal/dbengine"
)

// mysqlWorkspaceRunner executes workspace SQL for MariaDB and MySQL as a
// temporary account, so neither the client nor the SQL ever runs as root.
type mysqlWorkspaceRunner interface {
	QueryMySQLDatabase(ctx context.Context, projectDir, serviceName string, flavor compose.MySQLFlavor, database, login, password, sql string, table bool) (string, error)
	ImportMySQLDatabase(ctx context.Context, projectDir, serviceName string, flavor compose.MySQLFlavor, database, login, password string, contents []byte) error
}

// mysqlWorkspaceTarget resolves the engine of a MariaDB or MySQL database.
func (s *ManagedDatabases) mysqlWorkspaceTarget(ctx context.Context, item application.ManagedDatabase) (managedEngine, string, mysqlWorkspaceRunner, error) {
	engine, directory, err := s.provisionedEngine(ctx, item.Provider)
	if err != nil {
		return engine, "", nil, err
	}
	runner, ok := s.runner.(mysqlWorkspaceRunner)
	if !ok {
		return engine, "", nil, errors.New("database queries are not configured")
	}
	return engine, directory, runner, nil
}

func (s *ManagedDatabases) mysqlWorkspaceSchemas(ctx context.Context, item application.ManagedDatabase) ([]application.DatabaseSchema, error) {
	engine, directory, _, err := s.mysqlWorkspaceTarget(ctx, item)
	if err != nil {
		return nil, err
	}
	return dbengine.MySQLSchemas(ctx, engine.run(s.runner, directory), item.Name)
}

func (s *ManagedDatabases) runMySQLQuery(ctx context.Context, item application.ManagedDatabase, sql string) (application.DatabaseQueryResult, error) {
	var result application.DatabaseQueryResult
	engine, directory, runner, err := s.mysqlWorkspaceTarget(ctx, item)
	if err != nil {
		return result, err
	}
	table := dbengine.MySQLScript(sql)
	var output string
	var duration time.Duration
	err = dbengine.WithMySQLLogin(ctx, engine.run(s.runner, directory), item.Name, func(ctx context.Context, login, password string) error {
		started := time.Now()
		var queryErr error
		output, queryErr = runner.QueryMySQLDatabase(ctx, directory, engine.service, engine.flavor, item.Name, login, password, sql, table)
		duration = time.Since(started)
		return queryErr
	})
	switch {
	case err != nil:
		result.Duration = duration
		return result, dbengine.ErrQueryFailed
	case table:
		result.Output = output
	default:
		result = dbengine.MySQLResult(output)
	}
	result.Duration = duration
	return result, nil
}

// importMySQLDump restores a plain SQL dump as a temporary account that is
// limited to the selected database. SQL diagnostics must not expose dump data.
func (s *ManagedDatabases) importMySQLDump(ctx context.Context, item application.ManagedDatabase, contents []byte) error {
	engine, directory, runner, err := s.mysqlWorkspaceTarget(ctx, item)
	if err != nil {
		return err
	}
	lease, err := s.projectLocks.acquire(ctx, managedDatabaseProjectLockKey)
	if err != nil {
		return err
	}
	defer lease.release()
	err = dbengine.WithMySQLLogin(ctx, engine.run(s.runner, directory), item.Name, func(ctx context.Context, login, password string) error {
		return runner.ImportMySQLDatabase(ctx, directory, engine.service, engine.flavor, item.Name, login, password, contents)
	})
	if err != nil {
		return errors.New("dump import failed; check the format, privileges, conflicting objects, and database version")
	}
	return nil
}
