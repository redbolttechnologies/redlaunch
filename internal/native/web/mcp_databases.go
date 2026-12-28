package web

import (
	"context"
	"slices"
	"strings"

	"redlaunch/internal/application"
	"redlaunch/internal/native/databases"
)

func describeSchedule(schedule application.BackupSchedule) map[string]any {
	result := map[string]any{"enabled": schedule.Enabled, "frequency": schedule.ScheduleType, "hour": schedule.Hour, "minute": schedule.Minute, "retention_days": schedule.RetentionDays}
	if schedule.Weekday != "" {
		result["weekday"] = schedule.Weekday
	}
	if schedule.LastBackupStatus != "" {
		result["last_backup"], result["last_backup_status"] = day(schedule.LastBackupAt), schedule.LastBackupStatus
	}
	return result
}

func (s mcpSession) listDatabases(ctx context.Context, _ mcpArguments) (any, error) {
	var list databasesPage
	if _, _, err := s.loadDatabases(ctx, &list); err != nil {
		return nil, err
	}
	engines, all := []any{}, []any{}
	for _, engine := range list.Engines {
		item := map[string]any{"id": engine.ID, "name": engine.Name, "installed": engine.State == "installed"}
		if engine.State == "installed" {
			item["version"], item["update"], item["running"] = engine.Version, engine.Update, engine.Running
		} else if engine.Unavailable != "" {
			item["unavailable"] = engine.Unavailable
		}
		engines = append(engines, item)
	}
	for _, database := range list.Databases {
		item := map[string]any{"name": database.Name, "engine": database.Provider, "owner": database.Owner}
		if database.Schedule.ScheduleType != "" {
			item["backup_schedule"] = describeSchedule(database.Schedule)
		}
		all = append(all, item)
	}
	return map[string]any{"engines": engines, "databases": all}, nil
}

func (s mcpSession) getDatabase(ctx context.Context, arguments mcpArguments) (any, error) {
	database, err := s.databases.Database(ctx, arguments.Database)
	if err != nil {
		return nil, explained(s.databaseError("read database", err))
	}
	connections, err := s.databases.Connections(ctx, database.Name)
	if err != nil {
		return nil, err
	}
	backups, err := s.databases.Backups(database.Provider, database.Name)
	if err != nil {
		return nil, err
	}
	schedules, err := s.databases.Schedules(ctx)
	if err != nil {
		return nil, err
	}
	accounts, files := []any{}, []any{}
	for _, connection := range connections {
		accounts = append(accounts, map[string]string{"username": connection.Username, "connection_string": connection.URI})
	}
	for _, backup := range backups {
		files = append(files, map[string]any{"file": backup.FileName, "created_at": day(backup.CreatedAt), "bytes": backup.SizeBytes})
	}
	result := map[string]any{"name": database.Name, "engine": database.Provider, "owner": database.Owner, "connections": accounts, "backups": files}
	if schedule, exists := schedules[database.ID]; exists {
		result["backup_schedule"] = describeSchedule(schedule)
	}
	return result, nil
}

func (s mcpSession) listDatabaseUsers(ctx context.Context, _ mcpArguments) (any, error) {
	var list databasesPage
	if _, _, err := s.loadDatabases(ctx, &list); err != nil {
		return nil, err
	}
	users := []any{}
	for _, user := range list.Users {
		users = append(users, map[string]any{"username": user.User.Username, "engine": user.User.Provider, "owns": append([]string{}, user.Owns...), "can_use": append([]string{}, user.Databases...)})
	}
	return map[string]any{"users": users}, nil
}

func (s mcpSession) engineLogs(ctx context.Context, arguments mcpArguments) (any, error) {
	logs, err := s.databases.Logs(ctx, arguments.Engine)
	if err != nil {
		return nil, explained(s.databaseError("read database logs", err))
	}
	return lastLines(strings.Split(strings.TrimSpace(logs), "\n"), arguments.Lines)
}

// credentialTarget is the secret that receives a generated password. The
// password itself must not reach the client.
type credentialTarget struct{ application, variable string }

// credentialTarget checks the target before a password is generated, because it
// cannot be read again. It refuses to overwrite a secret unless replace is set.
func (s mcpSession) credentialTarget(ctx context.Context, arguments mcpArguments, replace bool) (credentialTarget, error) {
	a, err := s.findService(ctx, arguments.Application)
	if err != nil {
		return credentialTarget{}, err
	}
	target := credentialTarget{a.Name, arguments.Variable}
	if target.variable == "" {
		target.variable = "DATABASE_URL"
	}
	if name, err := application.ValidateEnvironmentVariableName(target.variable); err != nil || name != target.variable || name == "PORT" {
		return target, mcpError("Use a variable name of letters, digits, and underscores that does not start with a digit. PORT is reserved.")
	}
	secret, err := s.variableExists(ctx, a.Name, target.variable, true)
	if err != nil {
		return target, err
	}
	variable, err := s.variableExists(ctx, a.Name, target.variable, false)
	if err != nil {
		return target, err
	}
	if variable || secret && !replace {
		return target, mcpError(target.variable + " already exists in this application. Choose another variable name.")
	}
	return target, nil
}

// saveCredentials writes the connection string to the target.
func (s mcpSession) saveCredentials(ctx context.Context, target credentialTarget, done, uri string) (any, error) {
	// Nobody can read the password again, so a closed connection must not
	// interrupt this.
	if err := s.saveVariable(context.WithoutCancel(ctx), target.application, target.variable, uri, true); err != nil {
		s.logger.Error("save database credentials", "application", target.application, "error", err)
		return nil, mcpError(done + " However, the connection string could not be saved in the application. Use reset_database_password to create and save a new password.")
	}
	return map[string]string{"status": "done", "saved_as_secret": target.variable, "application": target.application, "next": "Restart the application to use the connection string."}, nil
}

// connectionString returns the connection string of a user, in which PASSWORD
// stands for the password.
func (s mcpSession) connectionString(ctx context.Context, database, username string) (string, error) {
	connections, err := s.databases.Connections(ctx, database)
	if err != nil {
		return "", explained(s.databaseError("read database connections", err))
	}
	for _, connection := range connections {
		if connection.Username == username {
			return connection.URI, nil
		}
	}
	return "", mcpError("This user has no access to this database.")
}

func withPassword(uri, password string) string {
	// Generated passwords consist of letters and digits only.
	return strings.Replace(uri, ":PASSWORD@", ":"+password+"@", 1)
}

func (s mcpSession) createDatabaseTool(ctx context.Context, arguments mcpArguments) (any, error) {
	users, err := s.databases.Users(ctx)
	if err != nil {
		return nil, err
	}
	owner := strings.TrimSpace(arguments.Owner)
	exists := slices.ContainsFunc(users, func(user application.ManagedDatabaseUserDetail) bool { return user.User.Username == owner })
	var target credentialTarget
	switch {
	case exists && arguments.Application != "":
		return nil, mcpError("This owner already exists, and its password is not known. Omit the application, or use reset_database_password afterwards.")
	case !exists && arguments.Application == "":
		return nil, mcpError("This owner does not exist yet. Name the application whose secret receives the connection string with the new password.")
	case !exists:
		if target, err = s.credentialTarget(ctx, arguments, false); err != nil {
			return nil, err
		}
	}
	credentials, err := s.databases.Create(ctx, arguments.Engine, arguments.Name, owner)
	if err != nil {
		return nil, explained(s.databaseError("create database", err))
	}
	if credentials == nil || target.application == "" {
		return nil, nil
	}
	return s.saveCredentials(ctx, target, "The database was created.", credentials.URI)
}

func (s mcpSession) deleteDatabaseTool(ctx context.Context, arguments mcpArguments) (any, error) {
	return s.databaseResult("delete database", s.databases.Delete(ctx, arguments.Database))
}

func (s mcpSession) databaseResult(action string, err error) (any, error) {
	if err != nil {
		return nil, explained(s.databaseError(action, err))
	}
	return nil, nil
}

func (s mcpSession) createDatabaseUserTool(ctx context.Context, arguments mcpArguments) (any, error) {
	database, err := s.databases.Database(ctx, arguments.Database)
	if err != nil {
		return nil, explained(s.databaseError("read database", err))
	}
	target, err := s.credentialTarget(ctx, arguments, false)
	if err != nil {
		return nil, err
	}
	credentials, err := s.databases.CreateUser(ctx, database.Provider, arguments.Username, []string{database.Name})
	if err != nil {
		return nil, explained(s.databaseError("create database user", err))
	}
	return s.saveNewPassword(ctx, target, "The user was created.", database.Name, credentials)
}

func (s mcpSession) resetDatabasePasswordTool(ctx context.Context, arguments mcpArguments) (any, error) {
	if _, err := s.connectionString(ctx, arguments.Database, arguments.Username); err != nil {
		return nil, err
	}
	target, err := s.credentialTarget(ctx, arguments, true)
	if err != nil {
		return nil, err
	}
	credentials, err := s.databases.ResetPassword(ctx, arguments.Username)
	if err != nil {
		return nil, explained(s.databaseError("change database password", err))
	}
	return s.saveNewPassword(ctx, target, "The password was changed.", arguments.Database, credentials)
}

func (s mcpSession) saveNewPassword(ctx context.Context, target credentialTarget, done, database string, credentials databases.Credentials) (any, error) {
	uri, err := s.connectionString(context.WithoutCancel(ctx), database, credentials.Username)
	if err != nil {
		return nil, mcpError(done + " However, the connection string could not be saved in the application. Use reset_database_password to create and save a new password.")
	}
	return s.saveCredentials(ctx, target, done, withPassword(uri, credentials.Password))
}

func (s mcpSession) setDatabaseAccessTool(ctx context.Context, arguments mcpArguments) (any, error) {
	return s.databaseResult("change database access", s.databases.SetAccess(ctx, arguments.Username, arguments.Databases))
}

func (s mcpSession) deleteDatabaseUserTool(ctx context.Context, arguments mcpArguments) (any, error) {
	return s.databaseResult("delete database user", s.databases.DeleteUser(ctx, arguments.Username))
}

func (s mcpSession) controlEngine(ctx context.Context, arguments mcpArguments) (any, error) {
	if !slices.Contains([]string{"start", "stop", "restart"}, arguments.Action) {
		return nil, mcpError("Select start, stop, or restart.")
	}
	return s.databaseResult(arguments.Action+" database engine", s.databases.Control(ctx, arguments.Engine, arguments.Action))
}

func (s mcpSession) startBackup(ctx context.Context, arguments mcpArguments) (any, error) {
	if _, err := s.databaseResult("start backup", s.databases.StartBackup(ctx, arguments.Database)); err != nil {
		return nil, err
	}
	return mcpStarted, nil
}

func (s mcpSession) startRestore(ctx context.Context, arguments mcpArguments) (any, error) {
	if _, err := s.databaseResult("start restore", s.databases.StartRestore(ctx, arguments.Database, arguments.File)); err != nil {
		return nil, err
	}
	return mcpStarted, nil
}

func (s mcpSession) setBackupSchedule(ctx context.Context, arguments mcpArguments) (any, error) {
	input := application.BackupScheduleInput{Enabled: arguments.Enabled, ScheduleType: arguments.Frequency, Hour: arguments.Hour, Minute: arguments.Minute, Weekday: arguments.Weekday, RetentionDays: arguments.RetentionDays}
	return s.databaseResult("save backup schedule", s.databases.SaveSchedule(ctx, arguments.Database, input))
}
