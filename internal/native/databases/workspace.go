package databases

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/dbengine"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

// queryOutputLimit bounds what a query returns to the browser.
const queryOutputLimit = 4 << 20

// ErrImportFailed replaces client diagnostics, which can contain data.
var ErrImportFailed = errors.New("the import failed")

// Schemas lists the tables of a database.
func (s *Service) Schemas(ctx context.Context, name string) ([]application.DatabaseSchema, error) {
	database, engine, record, err := s.target(ctx, name)
	if err != nil {
		return nil, err
	}
	if engine.flavor != "" {
		return dbengine.MySQLSchemas(ctx, s.sql(engine, record.Major), database.Name)
	}
	output, err := s.queryPostgres(ctx, database, engine, record, dbengine.PostgresSchemaQuery)
	if err != nil {
		return nil, err
	}
	return dbengine.PostgresSchemas(output)
}

// Query runs SQL with the rights of the database's owner. MariaDB and MySQL use
// a temporary account instead, whose rights end with the database.
func (s *Service) Query(ctx context.Context, name, sql string) (application.DatabaseQueryResult, error) {
	database, engine, record, err := s.target(ctx, name)
	if err != nil {
		return application.DatabaseQueryResult{}, err
	}
	if engine.flavor == "" {
		if err := dbengine.ValidatePostgresSQL(sql); err != nil {
			return application.DatabaseQueryResult{}, err
		}
		started := time.Now()
		output, err := s.queryPostgres(ctx, database, engine, record, sql)
		if err != nil {
			return application.DatabaseQueryResult{}, err
		}
		result := dbengine.PostgresResult(output)
		result.Duration = time.Since(started)
		return result, nil
	}
	if err := dbengine.ValidateSQL(sql); err != nil {
		return application.DatabaseQueryResult{}, err
	}
	script := dbengine.MySQLScript(sql)
	format := "--batch"
	if script {
		format = "--table"
	}
	limits, _, err := engine.flavor.Workspace()
	if err != nil {
		return application.DatabaseQueryResult{}, err
	}
	output := &limitedBuffer{limit: queryOutputLimit}
	var duration time.Duration
	err = dbengine.WithMySQLLogin(ctx, s.sql(engine, record.Major), database.Name, func(ctx context.Context, login, password string) error {
		ctx, cancel := context.WithTimeout(ctx, dbengine.QueryTimeout)
		defer cancel()
		command := workspaceCommand(engine, database.Name, login, password, format, "--init-command="+limits)
		command.Input, command.Output = strings.NewReader(sql), output
		started := time.Now()
		defer func() { duration = time.Since(started) }()
		return s.config.Runner.Execute(ctx, command)
	})
	if err != nil {
		return application.DatabaseQueryResult{}, dbengine.ErrQueryFailed
	}
	result := application.DatabaseQueryResult{Output: output.String()}
	if !script {
		result = dbengine.MySQLResult(output.String())
	}
	result.Duration = duration
	return result, nil
}

// queryPostgres sends SQL on standard input, because other users can see the
// arguments of a process. The restricted mode turns off psql's own commands.
func (s *Service) queryPostgres(ctx context.Context, database application.ManagedDatabase, engine Engine, record store.DatabaseEngine, sql string) (string, error) {
	if err := dbengine.CheckPostgresOwner(ctx, s.sql(engine, record.Major), database.Owner); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, dbengine.QueryTimeout)
	defer cancel()
	args := []string{"-X", "--no-password", "--csv", "--quiet", "--pset=footer=off", "--pset=null=NULL", "--set=ON_ERROR_STOP=1",
		"--username=" + database.Owner, "--dbname=" + database.Name, `--command=\restrict ` + rand.Text(), "--file=-"}
	if strings.Contains(strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n"), ";") {
		// A script changes everything or nothing. Statements such as VACUUM work
		// only on their own.
		args = append(args, "--single-transaction")
	}
	output := &limitedBuffer{limit: queryOutputLimit}
	command := asClient(postgresTool(record.Major, "psql"), args...)
	command.Env = []string{"PGCLIENTENCODING=UTF8", "PGOPTIONS=" + dbengine.PostgresQueryOptions}
	command.Input, command.Output = strings.NewReader(sql), output
	if err := s.config.Runner.Execute(ctx, command); err != nil {
		return "", dbengine.ErrQueryFailed
	}
	return output.String(), nil
}

// Import restores an uploaded dump with the same rights as Query. Neither the
// file nor diagnostics with its contents are kept.
func (s *Service) Import(ctx context.Context, name string, dump io.Reader) error {
	contents, err := io.ReadAll(io.LimitReader(dump, application.DatabaseDumpMaxBytes+1))
	if err != nil || len(contents) == 0 || len(contents) > application.DatabaseDumpMaxBytes {
		return errors.New("select a non-empty dump up to 32 MiB")
	}
	database, engine, record, err := s.target(ctx, name)
	if err != nil {
		return err
	}
	release, err := s.lock(ctx, engine.ID, lockWait)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, dbengine.ImportTimeout)
	defer cancel()
	if engine.flavor != "" {
		if err := dbengine.ValidateMySQLDump(contents); err != nil {
			return err
		}
		err = dbengine.WithMySQLLogin(ctx, s.sql(engine, record.Major), database.Name, func(ctx context.Context, login, password string) error {
			command := workspaceCommand(engine, database.Name, login, password, "--batch")
			command.Input, command.Output = bytes.NewReader(contents), io.Discard
			return s.config.Runner.Execute(ctx, command)
		})
	} else {
		if err := dbengine.CheckPostgresOwner(ctx, s.sql(engine, record.Major), database.Owner); err != nil {
			return err
		}
		program, args, input, importErr := dbengine.PostgresImport(database.Name, database.Owner, contents)
		if importErr != nil {
			return importErr
		}
		command := asClient(postgresTool(record.Major, program), append(args, "--no-password")...)
		command.Env = []string{"PGCLIENTENCODING=UTF8", "PGOPTIONS=" + dbengine.PostgresImportOptions}
		command.Input, command.Output = bytes.NewReader(input), io.Discard
		err = s.config.Runner.Execute(ctx, command)
	}
	if err != nil {
		return ErrImportFailed
	}
	return nil
}

func asClient(program string, args ...string) system.Command {
	return system.Command{Name: "runuser", Args: append([]string{"-u", clientUser, "--", program}, args...)}
}

// workspaceCommand connects as a temporary account. The options keep the client
// from running programs and reading files.
func workspaceCommand(engine Engine, database, login, password string, options ...string) system.Command {
	client, _, _ := engine.flavor.Tools()
	_, hardening, _ := engine.flavor.Workspace()
	command := asClient(client, append([]string{"--no-defaults", "--protocol=tcp", "--host=" + loopback, "--port=" + engine.Port, "--user=" + login, "--database=" + database,
		"--default-character-set=utf8mb4", "--connect-timeout=5", "--binary-mode", "--local-infile=0", hardening}, options...)...)
	command.Env = []string{"MYSQL_PWD=" + password}
	return command
}
