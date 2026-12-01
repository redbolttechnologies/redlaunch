package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/compose"
)

// mysqlWorkspaceRunner executes workspace SQL for MariaDB and MySQL as a
// temporary account, so neither the client nor the SQL ever runs as root.
type mysqlWorkspaceRunner interface {
	QueryMySQLDatabase(ctx context.Context, projectDir, serviceName string, flavor compose.MySQLFlavor, database, login, password, sql string, table bool) (string, error)
	ImportMySQLDatabase(ctx context.Context, projectDir, serviceName string, flavor compose.MySQLFlavor, database, login, password string, contents []byte) error
}

const mysqlWorkspaceLoginPrefix = "rlws_"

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

func mysqlFlavor(engine managedEngine) compose.MySQLFlavor {
	return engine.driver.(mysqlDriver).flavor
}

// mysqlWorkspaceSchemas lists the tables and columns of a database. The
// database is the only schema level MariaDB and MySQL have.
func (s *ManagedDatabases) mysqlWorkspaceSchemas(ctx context.Context, item application.ManagedDatabase) ([]application.DatabaseSchema, error) {
	engine, directory, _, err := s.mysqlWorkspaceTarget(ctx, item)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// This is trusted SQL over the system catalog, so it runs as root.
	output, err := engine.run(s.runner, directory)(ctx, `SELECT t.table_name, COALESCE(c.column_name, '')
FROM information_schema.tables t
LEFT JOIN information_schema.columns c ON c.table_schema = t.table_schema AND c.table_name = t.table_name
WHERE t.table_schema = `+mysqlQuoteLiteral(item.Name)+`
ORDER BY t.table_name, c.ordinal_position;`)
	if err != nil {
		return nil, errors.New("database tables could not be read")
	}
	schema := application.DatabaseSchema{Name: item.Name}
	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 2 {
			return nil, errors.New("database tables could not be read")
		}
		table, column := mysqlUnescape(fields[0]), mysqlUnescape(fields[1])
		if len(schema.Tables) == 0 || schema.Tables[len(schema.Tables)-1].Name != table {
			schema.Tables = append(schema.Tables, application.DatabaseTable{Name: table, SQL: mysqlTableSQL(item.Name, table)})
		}
		if column != "" {
			last := &schema.Tables[len(schema.Tables)-1]
			last.Columns = append(last.Columns, column)
		}
	}
	return []application.DatabaseSchema{schema}, nil
}

func mysqlTableSQL(database, table string) string {
	return "SELECT * FROM " + mysqlQuoteIdentifier(database) + "." + mysqlQuoteIdentifier(table) + " LIMIT 1000;"
}

// mysqlUnescape reverses the escapes of the client's --batch output.
func mysqlUnescape(value string) string {
	if !strings.Contains(value, `\`) {
		return value
	}
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' || i+1 == len(value) {
			out.WriteByte(value[i])
			continue
		}
		i++
		switch value[i] {
		case 't':
			out.WriteByte('\t')
		case 'n':
			out.WriteByte('\n')
		case '0':
			out.WriteString(`\0`)
		case '\\':
			out.WriteByte('\\')
		default:
			out.WriteByte('\\')
			out.WriteByte(value[i])
		}
	}
	return out.String()
}

// withMySQLWorkspaceLogin creates a temporary account that can only reach the
// selected database from inside the container, runs fn with its credentials,
// and always removes the account afterwards. If fn fails, its connections are
// killed first, because dropping an account does not end a running statement.
func (s *ManagedDatabases) withMySQLWorkspaceLogin(ctx context.Context, engine managedEngine, directory string, item application.ManagedDatabase, fn func(ctx context.Context, login, password string) error) error {
	var random [20]byte
	if _, err := rand.Read(random[:]); err != nil {
		return errors.New("could not secure the SQL workspace session")
	}
	login := mysqlWorkspaceLoginPrefix + hex.EncodeToString(random[:4])
	password := hex.EncodeToString(random[4:])
	account := mysqlQuoteLiteral(login) + "@'127.0.0.1'"
	run := engine.run(s.runner, directory)

	cleanup := func(kill bool) {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), managedCleanupTimeout)
		defer cancel()
		if kill {
			if ids, err := run(cleanupCtx, "SELECT id FROM information_schema.processlist WHERE user = "+mysqlQuoteLiteral(login)); err == nil {
				for _, id := range strings.Fields(ids) {
					if _, err := strconv.ParseUint(id, 10, 64); err == nil {
						_, _ = run(cleanupCtx, "KILL "+id)
					}
				}
			}
		}
		_, _ = run(cleanupCtx, "DROP USER IF EXISTS "+account)
	}

	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, err := run(setup, "CREATE USER "+account+" IDENTIFIED BY "+mysqlQuoteLiteral(password)+";\n"+
		"GRANT ALL PRIVILEGES ON "+mysqlQuoteGrantTarget(item.Name)+" TO "+account+";")
	cancel()
	if err != nil {
		cleanup(false)
		return errors.New("could not start the SQL workspace session")
	}
	err = fn(ctx, login, password)
	cleanup(err != nil)
	return err
}

func (s *ManagedDatabases) runMySQLQuery(ctx context.Context, item application.ManagedDatabase, sql string) (application.DatabaseQueryResult, error) {
	var result application.DatabaseQueryResult
	engine, directory, runner, err := s.mysqlWorkspaceTarget(ctx, item)
	if err != nil {
		return result, err
	}
	// A batch result cannot tell where one result set ends and the next begins,
	// so scripts with several statements use the client's table layout instead.
	table := strings.Contains(strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n"), ";")
	var output string
	err = s.withMySQLWorkspaceLogin(ctx, engine, directory, item, func(ctx context.Context, login, password string) error {
		started := time.Now()
		var queryErr error
		output, queryErr = runner.QueryMySQLDatabase(ctx, directory, engine.service, mysqlFlavor(engine), item.Name, login, password, sql, table)
		result.Duration = time.Since(started)
		return queryErr
	})
	if err != nil {
		return result, errors.New("SQL execution failed or exceeded its time/output limit; check the statement and database availability")
	}
	if table {
		result.Output = output
		return result, nil
	}
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if output == "" || len(lines) == 0 {
		return result, nil
	}
	columns := strings.Split(lines[0], "\t")
	rows := make([][]string, 0, len(lines)-1)
	for _, line := range lines[1:] {
		fields := strings.Split(line, "\t")
		if len(fields) != len(columns) {
			result.Output = output
			return result, nil
		}
		for i := range fields {
			fields[i] = mysqlUnescape(fields[i])
		}
		rows = append(rows, fields)
	}
	for i := range columns {
		columns[i] = mysqlUnescape(columns[i])
	}
	result.Columns, result.Rows = columns, rows
	if len(result.Rows) > 1000 {
		result.Rows = result.Rows[:1000]
		result.Truncated = true
	}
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
	err = s.withMySQLWorkspaceLogin(ctx, engine, directory, item, func(ctx context.Context, login, password string) error {
		return runner.ImportMySQLDatabase(ctx, directory, engine.service, mysqlFlavor(engine), item.Name, login, password, contents)
	})
	if err != nil {
		return errors.New("dump import failed; check the format, privileges, conflicting objects, and database version")
	}
	return nil
}
