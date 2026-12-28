package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/mcprpc"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/databases"
	"redlaunch/internal/native/job"
	"redlaunch/internal/native/runtimes"
	"redlaunch/internal/native/store"
)

// maxMCPLog limits the log text of one answer.
const maxMCPLog = 64 << 10

// mcpSession answers the messages of one request with the access of its token.
type mcpSession struct {
	*Handler
	token application.APIToken
}

// mcpTool is one operation. Connections that only read do not see the tools
// that change something.
type mcpTool struct {
	name, description  string
	changes            bool
	required, optional []string
	run                func(mcpSession, context.Context, mcpArguments) (any, error)
}

// mcpArguments contains the arguments of all tools. Pointers tell an omitted
// value from an empty one, where that matters.
type mcpArguments struct {
	Application     string                         `json:"application"`
	Name            string                         `json:"name"`
	Type            string                         `json:"type"`
	Command         *string                        `json:"command"`
	Runtime         *string                        `json:"runtime"`
	Line            *string                        `json:"line"`
	Fallback        *bool                          `json:"fallback"`
	DeleteFiles     bool                           `json:"delete_files"`
	Lines           int                            `json:"lines"`
	Value           string                         `json:"value"`
	Secret          bool                           `json:"secret"`
	ID              int64                          `json:"id"`
	Domain          *string                        `json:"domain"`
	Path            *string                        `json:"path"`
	ApplicationPath *string                        `json:"application_path"`
	Settings        application.ProxySettingsInput `json:"settings"`
	Engine          string                         `json:"engine"`
	Action          string                         `json:"action"`
	Database        string                         `json:"database"`
	Databases       []string                       `json:"databases"`
	Owner           string                         `json:"owner"`
	Username        string                         `json:"username"`
	Variable        string                         `json:"variable"`
	File            string                         `json:"file"`
	Enabled         bool                           `json:"enabled"`
	Frequency       string                         `json:"frequency"`
	Hour            int                            `json:"hour"`
	Minute          int                            `json:"minute"`
	Weekday         string                         `json:"weekday"`
	RetentionDays   int                            `json:"retention_days"`
}

// mcpProperties describes the arguments to the client.
var mcpProperties = func() map[string]map[string]any {
	property := func(kind, description string) map[string]any {
		return map[string]any{"type": kind, "description": description}
	}
	choice := func(description string, values ...string) map[string]any {
		return map[string]any{"type": "string", "description": description, "enum": values}
	}
	var runtimeIDs, engineIDs []string
	for _, runtime := range runtimes.All {
		runtimeIDs = append(runtimeIDs, runtime.ID)
	}
	for _, engine := range databases.Engines {
		engineIDs = append(engineIDs, engine.ID)
	}
	settings := application.StructSchema(reflect.TypeFor[application.ProxySettingsInput]())
	compression := settings["properties"].(map[string]any)["compression"].(map[string]any)["properties"].(map[string]any)
	compression["brotli"] = property("boolean", "Must be false, because Caddy's package contains no Brotli encoder.")
	return map[string]map[string]any{
		"application":      property("string", "Name of the application."),
		"name":             property("string", "Name of the item."),
		"type":             choice("service runs a program; static serves files.", apps.TypeService, apps.TypeStatic),
		"command":          property("string", "Start command of a service, without shell syntax. It is visible to other local users, so it must not contain secrets."),
		"runtime":          choice("Runtime of the service. An empty value selects none.", append(runtimeIDs, "")...),
		"line":             property("string", "Version line of the runtime, such as 1.26. See list_runtimes."),
		"fallback":         property("boolean", "Serve index.html of a static site for unknown paths."),
		"delete_files":     property("boolean", "Also delete the uploaded files and data permanently. Otherwise they stay on the server."),
		"lines":            map[string]any{"type": "integer", "minimum": 1, "maximum": 1000, "description": "Number of newest lines. The default is 200."},
		"value":            property("string", "Value of the variable."),
		"secret":           property("boolean", "Whether the variable is a secret, whose value nobody can read again. Ask the user to enter existing secrets in the panel instead."),
		"id":               map[string]any{"type": "integer", "minimum": 1, "description": "ID of the domain entry. See get_application."},
		"domain":           property("string", "Full domain name, whose DNS record points to this server."),
		"path":             property("string", "Public path prefix. The default is /."),
		"application_path": property("string", "Path prefix that the application receives instead. The default is /."),
		"settings":         settings,
		"engine":           choice("Database engine.", engineIDs...),
		"action":           choice("What to do with the engine.", "start", "stop", "restart"),
		"database":         property("string", "Name of the database."),
		"databases":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "All databases that the user may use, in addition to those it owns."},
		"owner":            property("string", "Database user that owns the database. It is created if it does not exist."),
		"username":         property("string", "Name of the database user."),
		"variable":         property("string", "Name of the secret that receives the connection string. The default is DATABASE_URL."),
		"file":             property("string", "File name of the backup. See get_database."),
		"enabled":          property("boolean", "Whether the schedule is active."),
		"frequency":        choice("How often to create a backup.", application.BackupScheduleHourly, application.BackupScheduleDaily, application.BackupScheduleWeekly),
		"hour":             map[string]any{"type": "integer", "minimum": 0, "maximum": 23, "description": "Hour in the server's time zone, unless hourly."},
		"minute":           map[string]any{"type": "integer", "minimum": 0, "maximum": 59},
		"weekday":          choice("Day of a weekly backup.", application.BackupWeekdays()...),
		"retention_days":   map[string]any{"type": "integer", "minimum": 1, "maximum": application.MaxBackupRetentionDays, "description": "Older scheduled and manual backups are deleted."},
	}
}()

var mcpTools = []mcpTool{
	{name: "list_applications", description: "List the applications with their state.", run: mcpSession.listApplications},
	{name: "get_application", description: "Read the settings, state, domains, upload directory, and names of the environment variables of an application.", required: []string{"application"}, run: mcpSession.getApplication},
	{name: "get_application_logs", description: "Read the newest log lines of a service. Known secret values are replaced.", required: []string{"application"}, optional: []string{"lines"}, run: mcpSession.applicationLogs},
	{name: "create_application", description: "Create a service or a static site. The user uploads the files afterwards, with an SSH key from the application's Deploy tab.", changes: true, required: []string{"name", "type"}, optional: []string{"command", "runtime", "line", "fallback"}, run: mcpSession.createApplicationTool},
	{name: "update_application", description: "Change settings of an application. Omitted settings stay as they are.", changes: true, required: []string{"application"}, optional: []string{"command", "runtime", "line", "fallback"}, run: mcpSession.updateApplicationTool},
	{name: "restart_application", description: "Start or restart a service, and check that it keeps running. Read the logs if it does not.", changes: true, required: []string{"application"}, run: mcpSession.restart},
	{name: "stop_application", description: "Stop a service. It stays stopped after a reboot.", changes: true, required: []string{"application"}, run: mcpSession.stop},
	{name: "delete_application", description: "Delete an application with its domains, SSH keys, API tokens, and environment variables.", changes: true, required: []string{"application", "delete_files"}, run: mcpSession.deleteApplicationTool},

	{name: "set_environment_variable", description: "Add or replace a variable of a service.", changes: true, required: []string{"application", "name", "value", "secret"}, run: mcpSession.setEnvironmentVariable},
	{name: "delete_environment_variable", description: "Delete a variable of a service.", changes: true, required: []string{"application", "name", "secret"}, run: mcpSession.deleteEnvironmentVariable},

	{name: "add_domain", description: "Publish an application on a domain. Caddy requests a certificate as soon as the DNS record points to this server.", changes: true, required: []string{"application", "domain"}, optional: []string{"path", "application_path"}, run: mcpSession.saveDomainTool},
	{name: "update_domain", description: "Change a domain entry of an application. Omitted values stay as they are.", changes: true, required: []string{"application", "id"}, optional: []string{"domain", "path", "application_path"}, run: mcpSession.saveDomainTool},
	{name: "delete_domain", description: "Stop publishing an application on a domain.", changes: true, required: []string{"application", "id"}, run: mcpSession.deleteDomainTool},
	{name: "get_proxy_settings", description: "Read the proxy settings of an application, or the defaults for all applications.", optional: []string{"application"}, run: mcpSession.getProxySettings},
	{name: "update_proxy_settings", description: "Replace the proxy settings of an application, or the defaults if no application is given. Omitted categories use the defaults; an empty category turns them off. Read the settings first and send all categories to keep.", changes: true, required: []string{"settings"}, optional: []string{"application"}, run: mcpSession.updateProxySettings},

	{name: "list_runtimes", description: "List installed and available runtime versions, with available updates and the end of support.", run: mcpSession.listRuntimes},
	{name: "check_runtime_updates", description: "Read the release information of all runtimes again. Nothing is installed.", changes: true, run: mcpSession.checkRuntimeUpdates},
	{name: "install_runtime", description: "Install a version line of a runtime, or update an installed line to its newest build. Continues in the background.", changes: true, required: []string{"runtime", "line"}, run: mcpSession.installRuntimeTool},
	{name: "roll_back_runtime", description: "Switch a version line back to the build before the last update.", changes: true, required: []string{"runtime", "line"}, run: mcpSession.rollBackRuntimeTool},

	{name: "list_databases", description: "List the database engines, the databases, and their backup schedules. Engines are installed, updated, and removed in the panel only.", run: mcpSession.listDatabases},
	{name: "get_database", description: "Read the owner, connection strings, and backups of a database. PASSWORD stands for the password.", required: []string{"database"}, run: mcpSession.getDatabase},
	{name: "list_database_users", description: "List the database users and the databases they can use.", run: mcpSession.listDatabaseUsers},
	{name: "get_database_engine_logs", description: "Read the newest log lines of a database engine.", required: []string{"engine"}, optional: []string{"lines"}, run: mcpSession.engineLogs},
	{name: "create_database", description: "Create a database. For a new owner, name the application whose secret receives the connection string with the generated password. For an existing owner, omit it.", changes: true, required: []string{"engine", "name", "owner"}, optional: []string{"application", "variable"}, run: mcpSession.createDatabaseTool},
	{name: "delete_database", description: "Delete a database with all of its data. Its backups are kept.", changes: true, required: []string{"database"}, run: mcpSession.deleteDatabaseTool},
	{name: "create_database_user", description: "Create a user for an existing database. A secret of an application receives the connection string with the generated password.", changes: true, required: []string{"username", "database", "application"}, optional: []string{"variable"}, run: mcpSession.createDatabaseUserTool},
	{name: "reset_database_password", description: "Give a database user a new generated password, and save the connection string as a secret of an application. The current password stops working immediately.", changes: true, required: []string{"username", "database", "application"}, optional: []string{"variable"}, run: mcpSession.resetDatabasePasswordTool},
	{name: "set_database_access", description: "Replace the databases that a user may use.", changes: true, required: []string{"username", "databases"}, run: mcpSession.setDatabaseAccessTool},
	{name: "delete_database_user", description: "Delete a database user that owns no database.", changes: true, required: []string{"username"}, run: mcpSession.deleteDatabaseUserTool},
	{name: "control_database_engine", description: "Start, stop, or restart an engine. All of its databases are affected.", changes: true, required: []string{"engine", "action"}, run: mcpSession.controlEngine},
	{name: "start_backup", description: "Back up a database now. Continues in the background.", changes: true, required: []string{"database"}, run: mcpSession.startBackup},
	{name: "restore_backup", description: "Replace the current tables and data of a database with a backup. Stop the applications that use it first. Continues in the background.", changes: true, required: []string{"database", "file"}, run: mcpSession.startRestore},
	{name: "set_backup_schedule", description: "Replace the backup schedule of a database.", changes: true, required: []string{"database", "enabled", "frequency", "minute", "retention_days"}, optional: []string{"hour", "weekday"}, run: mcpSession.setBackupSchedule},

	{name: "get_progress", description: "Read the progress and result of the last background operation of runtimes and of databases.", run: mcpSession.progress},
}

// mcpError is a message for the client about an expected failure.
type mcpError string

func (e mcpError) Error() string { return string(e) }

func explained(_ int, message string) error { return mcpError(message) }

func (s mcpSession) allowed(tool mcpTool) bool {
	return !tool.changes || s.token.Scope == application.APITokenScopeManage
}

func (s mcpSession) handle(ctx context.Context, request mcprpc.Request) (any, *mcprpc.Error) {
	switch request.Method {
	case "tools/list":
		tools := []mcprpc.Tool{}
		for _, tool := range mcpTools {
			if s.allowed(tool) {
				tools = append(tools, tool.describe())
			}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(request.Params, &params) != nil || params.Name == "" {
			return nil, mcprpc.Failure(-32602, "A tool name is required")
		}
		position := slices.IndexFunc(mcpTools, func(tool mcpTool) bool { return tool.name == params.Name && s.allowed(tool) })
		if position < 0 {
			return nil, mcprpc.Failure(-32602, "This tool does not exist, or this connection cannot use it")
		}
		tool := mcpTools[position]
		arguments, problem := tool.decode(params.Arguments)
		if problem != "" {
			return nil, mcprpc.Failure(-32602, problem)
		}
		return s.run(ctx, tool, arguments), nil
	default:
		return nil, mcprpc.Failure(-32601, "Method not found")
	}
}

func (s mcpSession) run(ctx context.Context, tool mcpTool, arguments mcpArguments) any {
	if tool.changes {
		s.logger.Info("change through MCP", "tool", tool.name, "client", s.token.DisplayName, "token_id", s.token.ID)
	}
	result, err := tool.run(s, ctx, arguments)
	if message, ok := err.(mcpError); ok {
		return mcprpc.ToolResult(string(message), true)
	}
	var output bytes.Buffer
	if err == nil {
		if result == nil {
			result = map[string]string{"status": "done"}
		}
		encoder := json.NewEncoder(&output)
		encoder.SetEscapeHTML(false)
		err = encoder.Encode(result)
	}
	if err != nil {
		s.logger.Error("answer MCP request", "tool", tool.name, "error", err)
		return mcprpc.ToolResult("The request failed. Check the panel log.", true)
	}
	return mcprpc.ToolResult(strings.TrimSpace(output.String()), false)
}

func (t mcpTool) describe() mcprpc.Tool {
	properties := map[string]any{}
	for _, name := range slices.Concat(t.required, t.optional) {
		properties[name] = mcpProperties[name]
	}
	return mcprpc.Tool{Name: t.name, Description: t.description, InputSchema: mcprpc.Schema(properties, t.required...),
		Annotations: map[string]any{"readOnlyHint": !t.changes, "destructiveHint": t.changes, "idempotentHint": !t.changes, "openWorldHint": false}}
}

// decode returns a message when the arguments do not match the description.
func (t mcpTool) decode(raw json.RawMessage) (mcpArguments, string) {
	var arguments mcpArguments
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return arguments, "The arguments must be an object"
	}
	for name, value := range fields {
		if !slices.Contains(t.required, name) && !slices.Contains(t.optional, name) {
			return arguments, "The arguments contain an unknown name"
		}
		if string(value) == "null" {
			return arguments, "The argument " + name + " must not be null"
		}
	}
	for _, name := range t.required {
		if value, ok := fields[name]; !ok || string(value) == `""` && name != "value" {
			return arguments, "The argument " + name + " is required"
		}
	}
	if !mcprpc.DecodeArguments(raw, &arguments) {
		return arguments, "An argument has the wrong type"
	}
	return arguments, ""
}

func lastLines(lines []string, count int) (any, error) {
	if count == 0 {
		count = 200
	}
	if count < 1 || count > 1000 {
		return nil, mcpError("Request 1 to 1000 lines.")
	}
	lines = lines[max(0, len(lines)-count):]
	text, truncated := strings.Join(lines, "\n"), false
	if len(text) > maxMCPLog {
		text, truncated = strings.ToValidUTF8(text[len(text)-maxMCPLog:], ""), true
	}
	return map[string]any{"log": text, "truncated": truncated}, nil
}

func day(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.UTC().Format(time.RFC3339)
}

func describeApplication(a apps.Overview) map[string]any {
	result := map[string]any{"name": a.Name, "type": a.Type}
	if a.Type == apps.TypeStatic {
		result["fallback"] = a.Fallback
		return result
	}
	result["state"], result["needs_restart"], result["command"], result["port"] = a.State, a.NeedsRestart, a.Command, a.Port
	if a.Runtime != "" {
		result["runtime"], result["line"] = a.Runtime, a.Line
	}
	return result
}

// find returns an application, or an explained error.
func (s mcpSession) find(ctx context.Context, name string) (apps.Overview, error) {
	a, err := s.applications.Get(ctx, name)
	if err != nil {
		return a, explained(s.applicationError(err))
	}
	return a, nil
}

// findService also refuses static sites, which run no program.
func (s mcpSession) findService(ctx context.Context, name string) (apps.Overview, error) {
	a, err := s.find(ctx, name)
	if err == nil && a.Type == apps.TypeStatic {
		err = mcpError("This application is a static site and has no program.")
	}
	return a, err
}

func (s mcpSession) listApplications(ctx context.Context, _ mcpArguments) (any, error) {
	all, err := s.applications.List(ctx)
	if err != nil {
		return nil, err
	}
	result := []any{}
	for _, a := range all {
		result = append(result, describeApplication(a))
	}
	return map[string]any{"applications": result}, nil
}

func (s mcpSession) getApplication(ctx context.Context, arguments mcpArguments) (any, error) {
	a, err := s.find(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	routes, err := s.proxy.Routes(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	result := describeApplication(a)
	result["linux_user"], result["upload_directory"] = a.User(), a.Directory()+"/app"
	domains := []any{}
	for _, route := range routes {
		domains = append(domains, describeRoute(route))
	}
	result["domains"] = domains
	if a.Type == apps.TypeStatic {
		return result, nil
	}
	environment, err := s.applications.Environment(ctx, a.Name)
	if err != nil {
		return nil, err
	}
	variables := []string{}
	for _, variable := range environment.Variables {
		variables = append(variables, variable.Name)
	}
	result["variables"], result["secrets"] = variables, append([]string{}, environment.Secrets...)
	return result, nil
}

func (s mcpSession) applicationLogs(ctx context.Context, arguments mcpArguments) (any, error) {
	a, err := s.findService(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	lines, err := s.applications.RedactedLogs(ctx, a.Name)
	if err != nil {
		return nil, err
	}
	return lastLines(lines, arguments.Lines)
}

// overlay changes the given settings only.
func (a mcpArguments) overlay(input apps.Input) apps.Input {
	if a.Command != nil {
		input.Command = *a.Command
	}
	if a.Runtime != nil {
		input.Runtime = *a.Runtime
		if input.Runtime == "" {
			input.Line = ""
		}
	}
	if a.Line != nil {
		input.Line = *a.Line
	}
	if a.Fallback != nil {
		input.Fallback = *a.Fallback
	}
	return input
}

func (s mcpSession) createApplicationTool(ctx context.Context, arguments mcpArguments) (any, error) {
	created, err := s.applications.Create(ctx, arguments.Name, arguments.Type, arguments.overlay(apps.Input{}))
	if err != nil {
		return nil, explained(s.applicationError(err))
	}
	return s.getApplication(ctx, mcpArguments{Application: created.Name})
}

func (s mcpSession) updateApplicationTool(ctx context.Context, arguments mcpArguments) (any, error) {
	a, err := s.find(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	input := arguments.overlay(apps.Input{Command: a.Command, Runtime: a.Runtime, Line: a.Line, Fallback: a.Fallback})
	if err := s.applications.Update(ctx, a.Name, input); err != nil {
		return nil, explained(s.applicationError(err))
	}
	return s.getApplication(ctx, mcpArguments{Application: a.Name})
}

func (s mcpSession) restart(ctx context.Context, arguments mcpArguments) (any, error) {
	return s.controlService(ctx, arguments.Application, s.applications.Restart)
}

func (s mcpSession) stop(ctx context.Context, arguments mcpArguments) (any, error) {
	return s.controlService(ctx, arguments.Application, s.applications.Stop)
}

func (s mcpSession) controlService(ctx context.Context, name string, change func(context.Context, string) error) (any, error) {
	a, err := s.findService(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := change(ctx, a.Name); err != nil {
		return nil, explained(s.applicationError(err))
	}
	return nil, nil
}

func (s mcpSession) deleteApplicationTool(ctx context.Context, arguments mcpArguments) (any, error) {
	if err := s.applications.Delete(ctx, arguments.Application, arguments.DeleteFiles); err != nil {
		return nil, explained(s.applicationError(err))
	}
	return nil, nil
}

// variableExists reports whether a variable is in the file of its kind.
func (s mcpSession) variableExists(ctx context.Context, application, name string, secret bool) (bool, error) {
	environment, err := s.applications.Environment(ctx, application)
	if err != nil || secret {
		return slices.Contains(environment.Secrets, name), err
	}
	for _, variable := range environment.Variables {
		if variable.Name == name {
			return true, nil
		}
	}
	return false, nil
}

func (s mcpSession) setEnvironmentVariable(ctx context.Context, arguments mcpArguments) (any, error) {
	a, err := s.findService(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	return nil, s.saveVariable(ctx, a.Name, arguments.Name, arguments.Value, arguments.Secret)
}

func (s mcpSession) saveVariable(ctx context.Context, application, name, value string, secret bool) error {
	exists, err := s.variableExists(ctx, application, name, secret)
	if err != nil {
		return err
	}
	original := ""
	if exists {
		original = name
	}
	if err := s.applications.SetVariable(ctx, application, secret, original, name, value); err != nil {
		return explained(s.applicationError(err))
	}
	return nil
}

func (s mcpSession) deleteEnvironmentVariable(ctx context.Context, arguments mcpArguments) (any, error) {
	a, err := s.findService(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	if exists, err := s.variableExists(ctx, a.Name, arguments.Name, arguments.Secret); err != nil {
		return nil, err
	} else if !exists {
		return nil, mcpError("This variable does not exist.")
	}
	if err := s.applications.DeleteVariable(ctx, a.Name, arguments.Secret, arguments.Name); err != nil {
		return nil, explained(s.applicationError(err))
	}
	return nil, nil
}

func describeRoute(route store.Route) map[string]any {
	return map[string]any{"id": route.ID, "domain": route.Host, "path": route.Path, "application_path": route.ServicePath}
}

// saveDomainTool adds a domain, or changes the one with the given ID.
func (s mcpSession) saveDomainTool(ctx context.Context, arguments mcpArguments) (any, error) {
	a, err := s.find(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	route := store.Route{Path: "/", ServicePath: "/"}
	if arguments.ID != 0 {
		if route, err = s.route(ctx, a, arguments.ID); err != nil {
			return nil, err
		}
	}
	route.ApplicationID, route.Port = a.ID, a.Port
	for _, value := range []struct{ given, target *string }{{arguments.Domain, &route.Host}, {arguments.Path, &route.Path}, {arguments.ApplicationPath, &route.ServicePath}} {
		if value.given != nil {
			*value.target = *value.given
		}
	}
	if err := s.proxy.SaveRoute(ctx, route); err != nil {
		return nil, explained(s.routeError(err))
	}
	return s.getApplication(ctx, mcpArguments{Application: a.Name})
}

func (s mcpSession) route(ctx context.Context, a apps.Overview, id int64) (store.Route, error) {
	routes, err := s.proxy.Routes(ctx, a.ID)
	if err != nil {
		return store.Route{}, err
	}
	for _, route := range routes {
		if route.ID == id {
			return route, nil
		}
	}
	return store.Route{}, mcpError("This application has no domain entry with this ID.")
}

func (s mcpSession) deleteDomainTool(ctx context.Context, arguments mcpArguments) (any, error) {
	a, err := s.find(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	if _, err := s.route(ctx, a, arguments.ID); err != nil {
		return nil, err
	}
	if err := s.proxy.DeleteRoute(ctx, a.ID, arguments.ID); err != nil {
		return nil, explained(s.routeError(err))
	}
	return nil, nil
}

// proxyScope returns the ID for proxy settings, which is 0 for the defaults.
func (s mcpSession) proxyScope(ctx context.Context, name string) (int64, error) {
	if name == "" {
		return 0, nil
	}
	a, err := s.find(ctx, name)
	return a.ID, err
}

func (s mcpSession) getProxySettings(ctx context.Context, arguments mcpArguments) (any, error) {
	id, err := s.proxyScope(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	own, defaults, err := s.proxy.Settings(ctx, id)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"defaults": application.ProxySettingsInputFrom(defaults)}
	if id != 0 {
		result["settings"] = application.ProxySettingsInputFrom(own)
	}
	return result, nil
}

func (s mcpSession) updateProxySettings(ctx context.Context, arguments mcpArguments) (any, error) {
	id, err := s.proxyScope(ctx, arguments.Application)
	if err != nil {
		return nil, err
	}
	if err := s.proxy.SaveSettings(ctx, id, application.ProxySettingsFromInput(arguments.Settings)); err != nil {
		// The reasons are fixed texts that never repeat the submitted values.
		if errors.Is(err, application.ErrInvalidProxySettings) {
			return nil, mcpError("Nothing was saved: " + err.Error() + ".")
		}
		return nil, explained(s.proxySettingsError(err))
	}
	return s.getProxySettings(ctx, arguments)
}

func (s mcpSession) listRuntimes(ctx context.Context, _ mcpArguments) (any, error) {
	all, err := s.runtimes.List(ctx)
	if err != nil {
		return nil, err
	}
	result := []any{}
	for _, runtime := range all {
		installed, available := []any{}, []any{}
		for _, line := range runtime.Installed {
			installed = append(installed, map[string]any{"line": line.Line, "version": line.Version, "previous_version": line.Previous, "update": line.Update,
				"default": line.Default, "support": line.Support, "support_ends": line.EndsOn})
		}
		for _, line := range runtime.Available {
			available = append(available, map[string]any{"line": line.Name, "version": line.Version, "long_term_support": line.LTS, "support_ends": line.EndsOn})
		}
		result = append(result, map[string]any{"id": runtime.ID, "name": runtime.Name, "source": runtime.Source, "installed": installed, "available": available,
			"checked_at": day(runtime.CheckedAt), "last_check_failed": runtime.CheckFailed})
	}
	return map[string]any{"runtimes": result}, nil
}

func (s mcpSession) checkRuntimeUpdates(ctx context.Context, _ mcpArguments) (any, error) {
	if err := s.runtimes.Check(ctx); err != nil {
		s.logger.Warn("check runtime releases", "error", err)
		return nil, mcpError("Some release information could not be read. The previous information is still available.")
	}
	return s.listRuntimes(ctx, mcpArguments{})
}

func (s mcpSession) installRuntimeTool(ctx context.Context, arguments mcpArguments) (any, error) {
	if err := s.runtimes.Install(ctx, *arguments.Runtime, *arguments.Line); err != nil {
		return nil, explained(s.runtimeError(err))
	}
	return mcpStarted, nil
}

var mcpStarted = map[string]string{"status": "started", "next": "Poll get_progress."}

func (s mcpSession) rollBackRuntimeTool(ctx context.Context, arguments mcpArguments) (any, error) {
	if err := s.runtimes.RollBack(ctx, *arguments.Runtime, *arguments.Line); err != nil {
		return nil, explained(s.runtimeError(err))
	}
	return nil, nil
}

func (s mcpSession) progress(context.Context, mcpArguments) (any, error) {
	describe := func(progress job.Progress, exists bool) any {
		if !exists {
			return map[string]string{"state": "none"}
		}
		steps := []any{}
		for _, stage := range progress.Stages {
			steps = append(steps, map[string]string{"step": stage.Label, "state": stage.State})
		}
		result := map[string]any{"operation": progress.Title, "state": progress.State, "steps": steps}
		if progress.Err != nil {
			result["error"] = progress.Err.Error()
		}
		return result
	}
	return map[string]any{"runtimes": describe(s.runtimes.Progress()), "databases": describe(s.databases.Progress())}, nil
}
