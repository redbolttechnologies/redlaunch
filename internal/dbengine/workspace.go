package dbengine

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"redlaunch/internal/application"
)

const (
	// maxSQL and maxRows limit one workspace query and its shown result.
	maxSQL  = 64 << 10
	maxRows = 1000

	workspaceLoginPrefix = "rlws_"
)

// ErrQueryFailed replaces client diagnostics, which can echo SQL literals.
var ErrQueryFailed = errors.New("SQL execution failed or exceeded its time/output limit; check the statement and database availability")

// ValidateSQL checks SQL entered in the workspace.
func ValidateSQL(sql string) error {
	if len(sql) > maxSQL || strings.TrimSpace(sql) == "" || strings.ContainsRune(sql, 0) {
		return errors.New("enter SQL (up to 64 KiB)")
	}
	return nil
}

// ValidatePostgresSQL also rejects psql commands.
func ValidatePostgresSQL(sql string) error {
	if err := ValidateSQL(sql); err != nil {
		return err
	}
	if strings.HasPrefix(strings.TrimSpace(sql), `\`) {
		return errors.New("enter SQL (up to 64 KiB); psql commands are not supported")
	}
	return nil
}

// PostgresSchemaQuery lists the user schemas, relations, and columns of a
// database in ordinal order. Run it as the database owner.
const PostgresSchemaQuery = `SELECT n.nspname, COALESCE(c.relname, ''), COALESCE(a.attname, '')
FROM pg_catalog.pg_namespace n
LEFT JOIN pg_catalog.pg_class c ON c.relnamespace = n.oid AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE left(n.nspname, 3) <> 'pg_' AND n.nspname <> 'information_schema'
ORDER BY n.nspname, c.relname, a.attnum;`

// PostgresSchemas reads the CSV output of PostgresSchemaQuery.
func PostgresSchemas(output string) ([]application.DatabaseSchema, error) {
	records, err := csv.NewReader(strings.NewReader(output)).ReadAll()
	if err != nil || len(records) == 0 || len(records[0]) != 3 {
		return nil, errors.New("database schemas could not be read")
	}
	var schemas []application.DatabaseSchema
	for _, row := range records[1:] {
		if len(schemas) == 0 || schemas[len(schemas)-1].Name != row[0] {
			schemas = append(schemas, application.DatabaseSchema{Name: row[0]})
		}
		if row[1] != "" {
			schema := &schemas[len(schemas)-1]
			if len(schema.Tables) == 0 || schema.Tables[len(schema.Tables)-1].Name != row[1] {
				schema.Tables = append(schema.Tables, application.DatabaseTable{Name: row[1], SQL: "SELECT * FROM " + PostgresIdentifier(row[0]) + "." + PostgresIdentifier(row[1]) + " LIMIT 1000;"})
			}
			if row[2] != "" {
				table := &schema.Tables[len(schema.Tables)-1]
				table.Columns = append(table.Columns, row[2])
			}
		}
	}
	return schemas, nil
}

// PostgresResult reads the CSV output of a workspace query.
func PostgresResult(output string) application.DatabaseQueryResult {
	records, err := csv.NewReader(strings.NewReader(output)).ReadAll()
	if err != nil {
		// Scripts with multiple result sets can have different column counts.
		return application.DatabaseQueryResult{Output: output}
	}
	if len(records) == 0 {
		return application.DatabaseQueryResult{}
	}
	return limitRows(records[0], records[1:])
}

func limitRows(columns []string, rows [][]string) application.DatabaseQueryResult {
	result := application.DatabaseQueryResult{Columns: columns, Rows: rows}
	if len(rows) > maxRows {
		result.Rows, result.Truncated = rows[:maxRows], true
	}
	return result
}

// CheckPostgresOwner refuses to offer arbitrary SQL under an administrative or
// host-access role, including inherited and SET ROLE memberships.
func CheckPostgresOwner(ctx context.Context, run SQL, owner string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	statement := fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM pg_roles WHERE
pg_has_role(%s, oid, 'MEMBER') AND (rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls
OR rolname IN ('pg_read_server_files', 'pg_write_server_files', 'pg_execute_server_program')));`, PostgresLiteral(owner))
	privileged, err := run(ctx, statement)
	if err != nil || strings.TrimSpace(privileged) != "f" {
		return errors.New("SQL workspace requires a non-administrative database owner without host-access privileges")
	}
	return nil
}

// MySQLSchemas lists the tables and columns of a database. The database is the
// only schema level MariaDB and MySQL have.
func MySQLSchemas(ctx context.Context, run SQL, database string) ([]application.DatabaseSchema, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// This is trusted SQL over the system catalog, so it runs as root.
	output, err := run(ctx, `SELECT t.table_name, COALESCE(c.column_name, '')
FROM information_schema.tables t
LEFT JOIN information_schema.columns c ON c.table_schema = t.table_schema AND c.table_name = t.table_name
WHERE t.table_schema = `+MySQLLiteral(database)+`
ORDER BY t.table_name, c.ordinal_position;`)
	if err != nil {
		return nil, errors.New("database tables could not be read")
	}
	schema := application.DatabaseSchema{Name: database}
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
			schema.Tables = append(schema.Tables, application.DatabaseTable{Name: table, SQL: "SELECT * FROM " + MySQLIdentifier(database) + "." + MySQLIdentifier(table) + " LIMIT 1000;"})
		}
		if column != "" {
			last := &schema.Tables[len(schema.Tables)-1]
			last.Columns = append(last.Columns, column)
		}
	}
	return []application.DatabaseSchema{schema}, nil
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

// WithMySQLLogin creates a temporary account that can only reach the selected
// database from this host, runs fn with its credentials, and always removes the
// account afterwards. If fn fails, its connections are killed first, because
// dropping an account does not end a running statement.
func WithMySQLLogin(ctx context.Context, run SQL, database string, fn func(ctx context.Context, login, password string) error) error {
	var random [20]byte
	if _, err := rand.Read(random[:]); err != nil {
		return errors.New("could not secure the SQL workspace session")
	}
	login := workspaceLoginPrefix + hex.EncodeToString(random[:4])
	password := hex.EncodeToString(random[4:])
	account := MySQLLiteral(login) + "@'127.0.0.1'"

	cleanup := func(kill bool) {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CleanupTimeout)
		defer cancel()
		if kill {
			if ids, err := run(cleanupCtx, "SELECT id FROM information_schema.processlist WHERE user = "+MySQLLiteral(login)); err == nil {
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
	_, err := run(setup, "CREATE USER "+account+" IDENTIFIED BY "+MySQLLiteral(password)+";\n"+
		"GRANT ALL PRIVILEGES ON "+mysqlGrantTarget(database)+" TO "+account+";")
	cancel()
	if err != nil {
		cleanup(false)
		return errors.New("could not start the SQL workspace session")
	}
	err = fn(ctx, login, password)
	cleanup(err != nil)
	return err
}

// MySQLScript reports whether SQL contains several statements. A batch result
// cannot tell where one result set ends and the next begins, so scripts need
// the client's table layout.
func MySQLScript(sql string) bool {
	return strings.Contains(strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n"), ";")
}

// MySQLResult reads the --batch output of a workspace query.
func MySQLResult(output string) application.DatabaseQueryResult {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if output == "" || len(lines) == 0 {
		return application.DatabaseQueryResult{}
	}
	columns := strings.Split(lines[0], "\t")
	rows := make([][]string, 0, len(lines)-1)
	for _, line := range lines[1:] {
		fields := strings.Split(line, "\t")
		if len(fields) != len(columns) {
			return application.DatabaseQueryResult{Output: output}
		}
		for i := range fields {
			fields[i] = mysqlUnescape(fields[i])
		}
		rows = append(rows, fields)
	}
	for i := range columns {
		columns[i] = mysqlUnescape(columns[i])
	}
	return limitRows(columns, rows)
}
