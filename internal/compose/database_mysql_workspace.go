package compose

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

// workspaceClient returns the client binary of a flavor, the session limits
// applied to interactive queries, and the options that turn off the client's
// own commands. The mysql client runs `system`, `source`, `tee` and similar
// commands itself, inside the container, so --binary-mode (which stops parsing
// every client command except \C and DELIMITER) is always on, and the options
// below disable the remaining file and shell access of each flavor.
func (f MySQLFlavor) workspaceClient() (client, limits, hardening string, err error) {
	switch f {
	case MySQLFlavorMariaDB:
		return "mariadb", "SET SESSION max_statement_time=30, lock_wait_timeout=5, innodb_lock_wait_timeout=5", "--sandbox", nil
	case MySQLFlavorMySQL:
		return "mysql", "SET SESSION max_execution_time=30000, lock_wait_timeout=5, innodb_lock_wait_timeout=5", "--skip-system-command", nil
	default:
		return "", "", "", errors.New("unsupported MySQL flavor")
	}
}

// mysqlWorkspaceScript logs in as a temporary account. The first stdin line is
// that account's password; the rest of stdin is the SQL. The login and the
// database are positional parameters ($0, $1), never part of the script text.
func mysqlWorkspaceScript(client, hardening, limits, format string) string {
	script := `IFS= read -r MYSQL_PWD && export MYSQL_PWD && exec ` + client +
		` --protocol=tcp --host=127.0.0.1 --user="$0" --database="$1" --default-character-set=utf8mb4 --connect-timeout=5 --binary-mode ` +
		hardening + ` ` + format
	if limits != "" {
		script += ` --init-command="` + limits + `"`
	}
	return script
}

func validMySQLWorkspaceArguments(serviceName, database, login, password string) bool {
	return strings.TrimSpace(serviceName) != "" && database != "" && login != "" && password != "" &&
		!strings.ContainsAny(password, "\r\n") && !strings.ContainsRune(database, 0) && !strings.ContainsRune(login, 0)
}

func (r CommandRunner) mysqlWorkspaceCommand(ctx context.Context, projectDir, serviceName string, flavor MySQLFlavor, database, login, password, format string, limited bool, body []byte) (*exec.Cmd, error) {
	client, limits, hardening, err := flavor.workspaceClient()
	if err != nil {
		return nil, err
	}
	if !limited {
		limits = ""
	}
	binary := r.Binary
	if binary == "" {
		binary = "docker"
	}
	composeFile, err := findComposeFile(projectDir)
	if err != nil {
		return nil, errors.New("managed Compose project is unavailable")
	}
	if err := r.verifyProjectOwnership(ctx, projectDir); err != nil {
		return nil, errors.New("managed Compose project ownership could not be verified")
	}
	command := composeCommand(ctx, binary, projectDir, composeFile, "exec", "-T", serviceName, "sh", "-c",
		mysqlWorkspaceScript(client, hardening, limits, format), login, database)
	command.Stdin = io.MultiReader(strings.NewReader(password+"\n"), bytes.NewReader(body))
	return command, nil
}

// QueryMySQLDatabase runs SQL, never client commands, as a temporary account
// that exists only for this call. As the account is limited to one database, a
// query cannot reach other databases, accounts or the host. The password is
// sent on stdin, and SQL diagnostics are withheld because they echo SQL
// literals. Tabular output is tab-separated with the client's backslash
// escapes; table selects the client's ASCII table layout for scripts.
func (r CommandRunner) QueryMySQLDatabase(ctx context.Context, projectDir, serviceName string, flavor MySQLFlavor, database, login, password, sql string, table bool) (string, error) {
	if !validMySQLWorkspaceArguments(serviceName, database, login, password) || strings.TrimSpace(sql) == "" || strings.ContainsRune(sql, 0) {
		return "", errors.New("invalid database query arguments")
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	format := "--batch"
	if table {
		format = "--table"
	}
	command, err := r.mysqlWorkspaceCommand(ctx, projectDir, serviceName, flavor, database, login, password, format, true, []byte(sql))
	if err != nil {
		return "", err
	}
	output, err := runStructuredCommand(command, "run database query", projectDir)
	if err != nil {
		return "", errors.New("SQL execution failed or exceeded its time/output limit; check the statement and database availability")
	}
	return string(output), nil
}

// ImportMySQLDatabase replays a plain SQL dump into one database as a
// temporary account limited to that database. The client stops at the first
// error, and no diagnostics are exposed because they may contain dump data.
func (r CommandRunner) ImportMySQLDatabase(ctx context.Context, projectDir, serviceName string, flavor MySQLFlavor, database, login, password string, contents []byte) error {
	if !validMySQLWorkspaceArguments(serviceName, database, login, password) || len(contents) == 0 || len(contents) > maxDatabaseDumpBytes {
		return errors.New("invalid dump import arguments")
	}
	if !utf8.Valid(contents) || bytes.ContainsRune(contents, 0) {
		return errors.New("dump must be UTF-8 SQL")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	command, err := r.mysqlWorkspaceCommand(ctx, projectDir, serviceName, flavor, database, login, password, "--batch", false, contents)
	if err != nil {
		return err
	}
	command.Stdout = newTailBuffer(maxCommandOutput)
	command.Stderr = newTailBuffer(maxCommandOutput)
	if err := command.Run(); err != nil {
		return errors.New("dump restore failed; no SQL diagnostics are exposed because they may contain secrets")
	}
	return nil
}
