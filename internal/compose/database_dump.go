package compose

import (
	"bytes"
	"context"
	"errors"

	"redlaunch/internal/dbengine"
)

// ImportPostgresDatabase restores into the selected database as its owner.
// SQL streams run under psql restricted mode: no shell, file, connection, or
// variable meta-commands are allowed. Custom archives use pg_restore directly.
func (r CommandRunner) ImportPostgresDatabase(ctx context.Context, projectDir, serviceName, database, owner string, contents []byte) error {
	if serviceName == "" {
		return errors.New("invalid dump import arguments")
	}
	program, arguments, contents, err := dbengine.PostgresImport(database, owner, contents)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, dbengine.ImportTimeout)
	defer cancel()
	binary := r.Binary
	if binary == "" {
		binary = "docker"
	}
	composeFile, err := findComposeFile(projectDir)
	if err != nil {
		return errors.New("managed Compose project is unavailable")
	}
	if err := r.verifyProjectOwnership(ctx, projectDir); err != nil {
		return errors.New("managed Compose project ownership could not be verified")
	}
	args := append([]string{"exec", "-T", "-e", "PGOPTIONS=" + dbengine.PostgresImportOptions, serviceName, program}, arguments...)
	command := composeCommand(ctx, binary, projectDir, composeFile, args...)
	command.Stdin = bytes.NewReader(contents)
	command.Stdout = newTailBuffer(maxCommandOutput)
	command.Stderr = newTailBuffer(maxCommandOutput)
	if err := command.Run(); err != nil {
		return errors.New("dump restore failed; no SQL diagnostics are exposed because they may contain secrets")
	}
	return nil
}
