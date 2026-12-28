package compose

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"

	"redlaunch/internal/dbengine"
)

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
	client, _, toolsErr := flavor.Tools()
	limits, hardening, err := flavor.Workspace()
	if err = errors.Join(toolsErr, err); err != nil {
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
	ctx, cancel := context.WithTimeout(ctx, dbengine.QueryTimeout)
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
	if !validMySQLWorkspaceArguments(serviceName, database, login, password) {
		return errors.New("invalid dump import arguments")
	}
	if err := dbengine.ValidateMySQLDump(contents); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, dbengine.ImportTimeout)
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
