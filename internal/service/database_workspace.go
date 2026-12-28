package service

import (
	"context"
	"errors"
	"io"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/dbengine"
)

type databaseQueryRunner interface {
	QueryPostgresDatabase(context.Context, string, string, string, string, string) (string, error)
}

// GetDatabaseWorkspace returns a managed database and its user schemas, tables,
// and columns in their PostgreSQL ordinal order.
func (s *ManagedDatabases) GetDatabaseWorkspace(ctx context.Context, name string) (application.ManagedDatabase, []application.DatabaseSchema, error) {
	item, err := s.workspaceDatabase(ctx, name)
	if err != nil {
		return item, nil, err
	}
	if item.Provider != application.ManagedDatabaseProviderPostgres {
		schemas, err := s.mysqlWorkspaceSchemas(ctx, item)
		return item, schemas, err
	}
	directory, runner, err := s.databaseQueryTarget(ctx, item)
	if err != nil {
		return item, nil, err
	}
	output, err := runner.QueryPostgresDatabase(ctx, directory, managedDatabaseServiceName, item.Name, item.Owner, dbengine.PostgresSchemaQuery)
	if err != nil {
		return item, nil, err
	}
	schemas, err := dbengine.PostgresSchemas(output)
	return item, schemas, err
}

// RunDatabaseQuery explicitly executes SQL using the database owner's role, or
// for MariaDB and MySQL a temporary account with the owner's access.
func (s *ManagedDatabases) RunDatabaseQuery(ctx context.Context, name, sql string) (application.DatabaseQueryResult, error) {
	var result application.DatabaseQueryResult
	if err := dbengine.ValidateSQL(sql); err != nil {
		return result, err
	}
	item, err := s.workspaceDatabase(ctx, name)
	if err != nil {
		return result, err
	}
	if item.Provider != application.ManagedDatabaseProviderPostgres {
		return s.runMySQLQuery(ctx, item, sql)
	}
	if err := dbengine.ValidatePostgresSQL(sql); err != nil {
		return result, err
	}
	directory, runner, err := s.databaseQueryTarget(ctx, item)
	if err != nil {
		return result, err
	}
	started := time.Now()
	output, err := runner.QueryPostgresDatabase(ctx, directory, managedDatabaseServiceName, item.Name, item.Owner, sql)
	duration := time.Since(started)
	if err != nil {
		return application.DatabaseQueryResult{Duration: duration}, dbengine.ErrQueryFailed
	}
	result = dbengine.PostgresResult(output)
	result.Duration = duration
	return result, nil
}

// ImportDatabaseDump restores uploaded bytes without using the upload's filename
// or retaining its contents on disk. SQL diagnostics must not expose dump data.
func (s *ManagedDatabases) ImportDatabaseDump(ctx context.Context, name string, source io.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	contents, err := io.ReadAll(io.LimitReader(source, application.DatabaseDumpMaxBytes+1))
	if err != nil || len(contents) == 0 || len(contents) > application.DatabaseDumpMaxBytes {
		return errors.New("select a non-empty SQL or custom-format dump up to 32 MiB")
	}
	item, err := s.workspaceDatabase(ctx, name)
	if err != nil {
		return err
	}
	if item.Provider != application.ManagedDatabaseProviderPostgres {
		return s.importMySQLDump(ctx, item, contents)
	}
	directory, _, err := s.databaseQueryTarget(ctx, item)
	if err != nil {
		return err
	}
	runner, ok := s.runner.(interface {
		ImportPostgresDatabase(context.Context, string, string, string, string, []byte) error
	})
	if !ok {
		return errors.New("database dump import is not configured")
	}
	lease, err := s.projectLocks.acquire(ctx, managedDatabaseProjectLockKey)
	if err != nil {
		return err
	}
	defer lease.release()
	if err := runner.ImportPostgresDatabase(ctx, directory, managedDatabaseServiceName, item.Name, item.Owner, contents); err != nil {
		return errors.New("dump import failed; check the format, owner permissions, conflicting objects, and PostgreSQL version")
	}
	return nil
}

// workspaceDatabase resolves the managed database a workspace request names.
func (s *ManagedDatabases) workspaceDatabase(ctx context.Context, name string) (application.ManagedDatabase, error) {
	var item application.ManagedDatabase
	name, err := application.ValidateManagedDatabaseName(name)
	if err != nil {
		return item, err
	}
	if err := s.requireEnabled(ctx); err != nil {
		return item, err
	}
	return s.repository.GetManagedDatabase(ctx, name)
}

// databaseQueryTarget prepares a Postgres database for SQL execution.
func (s *ManagedDatabases) databaseQueryTarget(ctx context.Context, item application.ManagedDatabase) (string, databaseQueryRunner, error) {
	postgres := managedEngines[application.ManagedDatabaseProviderPostgres]
	directory, err := s.engineDirectory(postgres)
	if err != nil {
		return "", nil, err
	}
	runner, ok := s.runner.(databaseQueryRunner)
	if !ok {
		return "", nil, errors.New("database queries are not configured")
	}
	if err := dbengine.CheckPostgresOwner(ctx, postgres.run(s.runner, directory), item.Owner); err != nil {
		return "", nil, err
	}
	return directory, runner, nil
}
