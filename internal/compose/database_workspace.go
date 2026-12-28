package compose

import (
	"context"
	"errors"
	"fmt"

	"redlaunch/internal/dbengine"
)

// QueryPostgresDatabase executes SQL, not psql commands, as the database owner.
// Local socket authentication stays inside the managed container. No shell is
// involved and SQL travels as one -c argument (never as a psql input script).
func (r CommandRunner) QueryPostgresDatabase(ctx context.Context, projectDir, serviceName, database, owner, sql string) (string, error) {
	arguments, err := dbengine.PostgresQuery(database, owner, sql)
	if err != nil || serviceName == "" {
		return "", errors.New("invalid database query arguments")
	}
	ctx, cancel := context.WithTimeout(ctx, dbengine.QueryTimeout)
	defer cancel()
	binary := r.Binary
	if binary == "" {
		binary = "docker"
	}
	composeFile, err := findComposeFile(projectDir)
	if err != nil {
		return "", fmt.Errorf("find Compose file: %w", err)
	}
	if err := r.verifyProjectOwnership(ctx, projectDir); err != nil {
		return "", err
	}
	command := composeCommand(ctx, binary, projectDir, composeFile, append([]string{
		"exec", "-T", "-e", "PGOPTIONS=" + dbengine.PostgresQueryOptions, serviceName, "psql"}, arguments...)...)
	output, err := runStructuredCommand(command, "run database query", projectDir)
	if err != nil {
		// PostgreSQL diagnostics can echo SQL literals, including secrets.
		return "", errors.New("SQL execution failed or exceeded its time/output limit; check the statement and database availability")
	}
	return string(output), nil
}
