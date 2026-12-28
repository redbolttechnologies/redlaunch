package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/databaseui"
	"redlaunch/internal/native/databases"
	"redlaunch/internal/native/job"
)

// Databases manages database engines, databases, users, and backups.
type Databases interface {
	List(context.Context) ([]databases.Overview, error)
	Install(ctx context.Context, provider, major string) error
	Update(ctx context.Context, provider string) error
	Remove(ctx context.Context, provider string) error
	Control(ctx context.Context, provider, action string) error
	Check(context.Context) error
	Logs(ctx context.Context, provider string) (string, error)
	Progress() (job.Progress, bool)

	Databases(context.Context) ([]application.ManagedDatabase, error)
	Database(ctx context.Context, name string) (application.ManagedDatabase, error)
	Create(ctx context.Context, provider, name, owner string) (*databases.Credentials, error)
	Delete(ctx context.Context, name string) error
	Connections(ctx context.Context, name string) ([]application.ManagedDatabaseConnection, error)

	Users(context.Context) ([]application.ManagedDatabaseUserDetail, error)
	CreateUser(ctx context.Context, provider, username string, databases []string) (databases.Credentials, error)
	ResetPassword(ctx context.Context, username string) (databases.Credentials, error)
	SetAccess(ctx context.Context, username string, databases []string) error
	DeleteUser(ctx context.Context, username string) error

	Backups(provider, database string) ([]databases.Backup, error)
	Kept(context.Context) ([]databases.KeptBackups, error)
	OpenBackup(provider, database, fileName string) (*os.File, error)
	DeleteBackup(ctx context.Context, provider, database, fileName string) error
	StartBackup(ctx context.Context, name string) error
	StartRestore(ctx context.Context, name, fileName string) error
	Schedules(context.Context) (map[int64]application.BackupSchedule, error)
	SaveSchedule(ctx context.Context, name string, input application.BackupScheduleInput) error

	Schemas(ctx context.Context, name string) ([]application.DatabaseSchema, error)
	Query(ctx context.Context, name, sql string) (application.DatabaseQueryResult, error)
	Import(ctx context.Context, name string, dump io.Reader) error
}

// databasesPage is the state of the page with all databases, users, and engines.
type databasesPage struct {
	Tab       string
	Engines   []databases.Overview
	Databases []databaseRow
	Users     []userRow
	Kept      []databases.KeptBackups
	Dialog    *databaseDialog
}

type databaseRow struct {
	application.ManagedDatabase
	Engine   string
	Schedule application.BackupSchedule
}

type userRow struct {
	application.ManagedDatabaseUserDetail
	Engine string
	Owns   []string
}

// Installed returns the engines that can be used.
func (p databasesPage) Installed() []databases.Overview {
	return slices.DeleteFunc(slices.Clone(p.Engines), func(e databases.Overview) bool { return e.State != "installed" })
}

// databaseDialog is a form for a database or a database user.
type databaseDialog struct {
	// Action is "create", "create-user", or "access".
	Action, Provider, Name, Owner string
	Options                       []accessOption
	Error                         string
}

type accessOption struct {
	Name, Engine string
	Selected     bool
}

// confirmation is a dialog that asks before a change.
type confirmation struct {
	Title, Text string
	// Action receives Fields. Cancel is the page behind the dialog.
	Action, Cancel, Button string
	Fields                 map[string]string
	Destructive            bool
}

// databasePage is the state of the page of one database.
type databasePage struct {
	application.ManagedDatabase
	Engine      databases.Overview
	Tab         string
	Connections []application.ManagedDatabaseConnection
	Backups     []databases.Backup
	Schedule    application.BackupSchedule
	Weekdays    []string
}

// enginePage shows the state and the logs of one engine.
type enginePage struct {
	databases.Overview
	Logs []string
}

var databaseNotices = map[string]string{
	"created":  "The database was created.",
	"deleted":  "The database was deleted. Its backups were kept.",
	"user":     "The database user was deleted.",
	"access":   "The access was changed.",
	"checked":  "The version information is up to date.",
	"backup":   "The backup was deleted.",
	"schedule": "The backup schedule was saved.",
	"start":    "The engine is running.",
	"restart":  "The engine was restarted.",
	"stop":     "The engine was stopped. Applications cannot use its databases until you start it again.",
	"imported": "The dump was imported.",
}

// databaseMessage explains an expected failure. Other failures return an empty
// string.
func databaseMessage(err error) (int, string) {
	var unavailable *databases.UnavailableError
	switch {
	case errors.Is(err, application.ErrManagedDatabaseNotFound):
		return http.StatusNotFound, "This database does not exist anymore."
	case errors.Is(err, application.ErrManagedDatabaseUserNotFound):
		return http.StatusNotFound, "This database user does not exist anymore."
	case errors.Is(err, application.ErrBackupNotFound), errors.Is(err, application.ErrBackupFileNameInvalid):
		return http.StatusNotFound, "This backup does not exist anymore."
	case errors.Is(err, job.ErrRunning), errors.Is(err, databases.ErrBusy):
		return http.StatusConflict, "A backup, restore, or package change is running. Try again when it has finished."
	case errors.Is(err, databases.ErrNotRunning):
		return http.StatusConflict, "The database engine is not running. Start it first."
	case errors.Is(err, databases.ErrNotInstalled):
		return http.StatusConflict, "This database engine is not installed."
	case errors.Is(err, databases.ErrInstalled):
		return http.StatusConflict, "This database engine is already installed."
	case errors.Is(err, databases.ErrInUse):
		return http.StatusConflict, "The engine still has databases. Delete them first. Their backups are kept."
	case errors.Is(err, databases.ErrUnmanagedDatabases):
		return http.StatusConflict, "The engine contains databases that were not created in this panel, so it was not removed."
	case errors.Is(err, databases.ErrUpToDate):
		return http.StatusConflict, "The newest version is already installed."
	case errors.Is(err, databases.ErrVersion), errors.Is(err, application.ErrManagedDatabaseProviderInvalid):
		return http.StatusBadRequest, "Select a supported engine and version."
	case errors.As(err, &unavailable):
		return http.StatusConflict, unavailable.Reason
	case errors.Is(err, application.ErrManagedDatabaseAlreadyExists):
		return http.StatusConflict, "A database with this name already exists."
	case errors.Is(err, application.ErrManagedDatabaseUserAlreadyExists):
		return http.StatusConflict, "A database user with this name already exists."
	case errors.Is(err, databases.ErrUserUnmanaged):
		return http.StatusConflict, "This user already exists in the engine, but was not created in this panel. Choose another name."
	case errors.Is(err, application.ErrManagedDatabaseProviderMismatch):
		return http.StatusConflict, "This user belongs to another database engine."
	case errors.Is(err, application.ErrManagedDatabaseUserOwnsDatabase):
		return http.StatusConflict, "This user owns a database, so it cannot be deleted."
	case errors.Is(err, databases.ErrNameReserved):
		return http.StatusBadRequest, "This name is reserved. Choose another one."
	case errors.Is(err, application.ErrManagedDatabaseUserTooLong):
		return http.StatusBadRequest, "MySQL user names can have at most 32 characters."
	case errors.Is(err, databases.ErrNameInvalid), errors.Is(err, application.ErrDatabaseNameRequired), errors.Is(err, application.ErrDatabaseNameTooLong),
		errors.Is(err, application.ErrDatabaseNameInvalid), errors.Is(err, application.ErrDatabaseUserRequired), errors.Is(err, application.ErrDatabaseUserTooLong),
		errors.Is(err, application.ErrDatabaseUserInvalid):
		return http.StatusBadRequest, "Use up to 63 letters, digits, hyphens, and underscores, and start with a letter."
	case errors.Is(err, application.ErrBackupScheduleTypeInvalid), errors.Is(err, application.ErrBackupMinuteInvalid), errors.Is(err, application.ErrBackupHourInvalid),
		errors.Is(err, application.ErrBackupWeekdayInvalid), errors.Is(err, application.ErrBackupRetentionInvalid):
		return http.StatusBadRequest, "Enter a valid time, a weekday for weekly backups, and 1–3650 days."
	}
	// The engines refuse some changes for reasons that the panel cannot see.
	switch text := strings.ToLower(err.Error()); {
	case strings.Contains(text, "being accessed by other users"):
		return http.StatusConflict, "Programs are still connected to this database. Stop them and try again."
	case strings.Contains(text, "objects depend on it"):
		return http.StatusConflict, "This user still owns tables or other objects. Delete them or change their owner first."
	}
	return http.StatusInternalServerError, ""
}

func (h *Handler) databaseError(action string, err error) (int, string) {
	status, message := databaseMessage(err)
	if message == "" {
		h.logger.Error(action, "error", err)
		message = "The change failed. Check the panel log."
	}
	return status, message
}

func (h *Handler) databasesPage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	data := page{Notice: databaseNotices[query.Get("done")]}
	list := databasesPage{Tab: query.Get("tab")}
	name := query.Get("name")
	switch action := query.Get("action"); action {
	case "create", "create-user", "access":
		list.Dialog = &databaseDialog{Action: action, Name: name}
	case "delete-user":
		data.Confirm = &confirmation{Title: "Delete database user", Text: "Programs that use " + name + " lose access.", Button: "Delete user", Destructive: true,
			Action: "/database-users/delete", Cancel: "/databases?tab=users", Fields: map[string]string{"name": name}}
	case "password":
		data.Confirm = &confirmation{Title: "Create new password", Text: "The current password of " + name + " stops working immediately. The new password is shown once.", Button: "Create password",
			Action: "/database-users/password", Cancel: "/databases?tab=users", Fields: map[string]string{"name": name}}
	case "delete-backup":
		data.Confirm = confirmBackupDeletion(query.Get("engine"), name, query.Get("file"), "/databases")
	case "update", "remove", "stop", "restart":
		if engine, err := databases.Find(query.Get("engine")); err == nil {
			data.Confirm = confirmEngineChange(engine, action)
		}
	}
	h.writeDatabases(w, r, http.StatusOK, data, list)
}

func confirmEngineChange(engine databases.Engine, action string) *confirmation {
	result := &confirmation{Action: "/database-engines/" + engine.ID + "/" + action, Cancel: "/databases?tab=engines"}
	switch action {
	case "update":
		result.Title, result.Button = "Update "+engine.Name, "Update and restart"
		result.Text = engine.Name + " restarts, and every open connection ends. Create backups first."
	case "remove":
		result.Title, result.Button, result.Destructive = "Remove "+engine.Name, "Remove engine", true
		result.Text = "This removes the packages, the configuration, and all database users of " + engine.Name + ". Backups are kept."
	case "stop":
		result.Title, result.Button, result.Destructive = "Stop "+engine.Name, "Stop engine", true
		result.Text = "Applications cannot use its databases until you start it again. It starts again after a reboot."
	default:
		result.Title, result.Button = "Restart "+engine.Name, "Restart engine"
		result.Text = "Every open connection ends."
	}
	return result
}

func confirmBackupDeletion(provider, database, file, cancel string) *confirmation {
	return &confirmation{Title: "Delete backup", Text: "This permanently deletes " + file + " of " + database + ".", Button: "Delete backup", Destructive: true,
		Action: "/database-backups/" + url.PathEscape(provider) + "/" + url.PathEscape(database) + "/delete", Cancel: cancel, Fields: map[string]string{"file": file}}
}

func (h *Handler) writeDatabases(w http.ResponseWriter, r *http.Request, status int, data page, list databasesPage) {
	data.Title, data.Active = "Databases", "databases"
	all, users, err := h.loadDatabases(r.Context(), &list)
	if err != nil {
		h.fail(w, "list databases", err)
		return
	}
	if len(list.Installed()) == 0 {
		// Nothing else works without an engine.
		list.Tab = "engines"
	}
	if !slices.Contains([]string{"databases", "users", "engines"}, list.Tab) {
		list.Tab = "databases"
	}
	if dialog := list.Dialog; dialog != nil {
		list.Tab = "users"
		switch {
		case len(list.Installed()) == 0:
			list.Dialog, list.Tab = nil, "engines"
		case dialog.Action == "create":
			list.Tab = "databases"
		default:
			provider, granted := "", dialog.Options
			if dialog.Action == "access" {
				i := slices.IndexFunc(users, func(u application.ManagedDatabaseUserDetail) bool { return u.User.Username == dialog.Name })
				if i < 0 {
					list.Dialog = nil
					break
				}
				provider = users[i].User.Provider
				if dialog.Error == "" {
					for _, name := range users[i].Databases {
						granted = append(granted, accessOption{Name: name})
					}
				}
			}
			dialog.Options = nil
			for _, database := range all {
				if (provider == "" || provider == database.Provider) && !(provider != "" && database.Owner == dialog.Name) {
					dialog.Options = append(dialog.Options, accessOption{Name: database.Name, Engine: engineName(database.Provider),
						Selected: slices.ContainsFunc(granted, func(o accessOption) bool { return o.Name == database.Name })})
				}
			}
		}
	}
	data.Databases = &list
	h.writePage(w, r, status, "databases.html", data)
}

func (h *Handler) loadDatabases(ctx context.Context, list *databasesPage) ([]application.ManagedDatabase, []application.ManagedDatabaseUserDetail, error) {
	engines, enginesErr := h.databases.List(ctx)
	all, databasesErr := h.databases.Databases(ctx)
	users, usersErr := h.databases.Users(ctx)
	schedules, schedulesErr := h.databases.Schedules(ctx)
	kept, keptErr := h.databases.Kept(ctx)
	if err := errors.Join(enginesErr, databasesErr, usersErr, schedulesErr, keptErr); err != nil {
		return nil, nil, err
	}
	list.Engines, list.Kept = engines, kept
	for _, database := range all {
		list.Databases = append(list.Databases, databaseRow{ManagedDatabase: database, Engine: engineName(database.Provider), Schedule: schedules[database.ID]})
	}
	for _, user := range users {
		row := userRow{ManagedDatabaseUserDetail: user, Engine: engineName(user.User.Provider)}
		for _, database := range all {
			if database.Owner == user.User.Username {
				row.Owns = append(row.Owns, database.Name)
			}
		}
		list.Users = append(list.Users, row)
	}
	return all, users, nil
}

func engineName(provider string) string {
	engine, err := databases.Find(provider)
	if err != nil {
		return provider
	}
	return engine.Name
}

func (h *Handler) createDatabase(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	dialog := databaseDialog{Action: "create", Provider: r.PostForm.Get("engine"), Name: strings.TrimSpace(r.PostForm.Get("name")), Owner: strings.TrimSpace(r.PostForm.Get("owner"))}
	credentials, err := h.databases.Create(r.Context(), dialog.Provider, dialog.Name, dialog.Owner)
	if err != nil {
		status, message := h.databaseError("create database", err)
		dialog.Error = message
		h.writeDatabases(w, r, status, page{}, databasesPage{Dialog: &dialog})
		return
	}
	if credentials == nil {
		http.Redirect(w, r, databasePath(dialog.Name)+"?done=created", http.StatusSeeOther)
		return
	}
	// The password must not reach the browser's history or a log, so there is no
	// redirect to a page that shows it.
	h.writeDatabase(w, r, http.StatusCreated, page{Credentials: credentials, Notice: databaseNotices["created"]}, dialog.Name, "connection")
}

func (h *Handler) createDatabaseUser(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	dialog := databaseDialog{Action: "create-user", Provider: r.PostForm.Get("engine"), Name: strings.TrimSpace(r.PostForm.Get("name"))}
	selected := r.PostForm["databases"]
	credentials, err := h.databases.CreateUser(r.Context(), dialog.Provider, dialog.Name, selected)
	if err != nil {
		status, message := h.databaseError("create database user", err)
		if errors.Is(err, application.ErrManagedDatabaseNotFound) {
			message = "Select only databases of the selected engine."
		}
		dialog.Error = message
		for _, name := range selected {
			dialog.Options = append(dialog.Options, accessOption{Name: name})
		}
		h.writeDatabases(w, r, status, page{}, databasesPage{Dialog: &dialog})
		return
	}
	h.writeDatabases(w, r, http.StatusCreated, page{Credentials: &credentials}, databasesPage{Tab: "users"})
}

func (h *Handler) resetDatabasePassword(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	credentials, err := h.databases.ResetPassword(r.Context(), r.PostForm.Get("name"))
	if err != nil {
		h.databaseUserFailed(w, r, "change database password", err)
		return
	}
	h.writeDatabases(w, r, http.StatusOK, page{Credentials: &credentials}, databasesPage{Tab: "users"})
}

func (h *Handler) setDatabaseAccess(w http.ResponseWriter, r *http.Request) {
	h.changeDatabaseUser(w, r, "access", func(ctx context.Context, name string) error {
		return h.databases.SetAccess(ctx, name, r.PostForm["databases"])
	})
}

func (h *Handler) deleteDatabaseUser(w http.ResponseWriter, r *http.Request) {
	h.changeDatabaseUser(w, r, "user", h.databases.DeleteUser)
}

func (h *Handler) changeDatabaseUser(w http.ResponseWriter, r *http.Request, done string, change func(ctx context.Context, name string) error) {
	if !h.validForm(w, r) {
		return
	}
	if err := change(r.Context(), r.PostForm.Get("name")); err != nil {
		h.databaseUserFailed(w, r, "change database user", err)
		return
	}
	http.Redirect(w, r, "/databases?tab=users&done="+done, http.StatusSeeOther)
}

func (h *Handler) databaseUserFailed(w http.ResponseWriter, r *http.Request, action string, err error) {
	status, message := h.databaseError(action, err)
	h.writeDatabases(w, r, status, page{Error: message}, databasesPage{Tab: "users"})
}

func (h *Handler) checkEngines(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	// The answer must be ready before the server's write limit.
	ctx, cancel := context.WithTimeout(r.Context(), 80*time.Second)
	defer cancel()
	if err := h.databases.Check(ctx); err != nil {
		h.logger.Warn("check database versions", "error", err)
		h.writeDatabases(w, r, http.StatusOK, page{Error: "The package lists could not be updated. The previous information is still shown."}, databasesPage{Tab: "engines"})
		return
	}
	http.Redirect(w, r, "/databases?tab=engines&done=checked", http.StatusSeeOther)
}

func (h *Handler) changeEngine(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	provider, action := r.PathValue("engine"), r.PathValue("action")
	next := "/database-progress"
	var err error
	switch action {
	case "install":
		err = h.databases.Install(r.Context(), provider, r.PostForm.Get("version"))
	case "update":
		err = h.databases.Update(r.Context(), provider)
	case "remove":
		err = h.databases.Remove(r.Context(), provider)
	case "start", "stop", "restart":
		next = "/databases?tab=engines&done=" + action
		err = h.databases.Control(r.Context(), provider, action)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		status, message := h.databaseError(action+" database engine", err)
		h.writeDatabases(w, r, status, page{Error: message}, databasesPage{Tab: "engines"})
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (h *Handler) enginePage(w http.ResponseWriter, r *http.Request) {
	engines, err := h.databases.List(r.Context())
	if err != nil {
		h.fail(w, "list database engines", err)
		return
	}
	i := slices.IndexFunc(engines, func(e databases.Overview) bool { return e.ID == r.PathValue("engine") && e.State == "installed" })
	if i < 0 {
		http.Redirect(w, r, "/databases?tab=engines", http.StatusSeeOther)
		return
	}
	data := page{Title: engines[i].Name, Active: "databases", Engine: &enginePage{Overview: engines[i]}}
	logs, err := h.databases.Logs(r.Context(), engines[i].ID)
	if err != nil {
		h.logger.Error("read database logs", "error", err)
		data.Error = "The log could not be read. Check the panel log."
	} else if logs = strings.TrimSpace(logs); logs != "" {
		data.Engine.Logs = strings.Split(logs, "\n")
	}
	h.writePage(w, r, http.StatusOK, "database-engine.html", data)
}

// databaseProgressPage follows a job. The parameter names the database whose
// page is behind the dialog.
func (h *Handler) databaseProgressPage(w http.ResponseWriter, r *http.Request) {
	progress := h.databaseProgress(r)
	if progress == nil {
		http.Redirect(w, r, "/databases", http.StatusSeeOther)
		return
	}
	if name := r.URL.Query().Get("database"); name != "" {
		h.writeDatabase(w, r, http.StatusOK, page{Progress: progress}, name, "backups")
		return
	}
	h.writeDatabases(w, r, http.StatusOK, page{Progress: progress}, databasesPage{Tab: "engines"})
}

func (h *Handler) databaseStatus(w http.ResponseWriter, r *http.Request) {
	progress := h.databaseProgress(r)
	if progress == nil {
		http.NotFound(w, r)
		return
	}
	h.write(w, http.StatusOK, "progress", progress)
}

func (h *Handler) databaseProgress(r *http.Request) *progress {
	current, ok := h.databases.Progress()
	if !ok {
		return nil
	}
	result := &progress{
		State: current.State, Title: current.Title, Stages: current.Stages,
		RetryMessage: "The browser could not refresh the progress.",
		Content:      ".settings-page", CloseURL: "/databases?tab=engines", StatusURL: "/database-progress/status",
	}
	if name := r.URL.Query().Get("database"); name != "" {
		result.CloseURL = databasePath(name) + "?tab=backups"
		result.StatusURL += "?database=" + url.QueryEscape(name)
	}
	if current.State == "failed" {
		result.ErrorTitle, result.Error = "The operation did not finish.", current.Err.Error()
	}
	return result
}

func databasePath(name string) string { return "/databases/" + url.PathEscape(name) }

func (h *Handler) databasePage(w http.ResponseWriter, r *http.Request) {
	query, name := r.URL.Query(), r.PathValue("name")
	data := page{Notice: databaseNotices[query.Get("done")]}
	tab, file := query.Get("tab"), query.Get("file")
	switch query.Get("action") {
	case "delete":
		data.Confirm = &confirmation{Title: "Delete database", Text: "This deletes " + name + " with all of its data. Backups are kept, but changes after the last backup are lost.", Button: "Delete database",
			Destructive: true, Action: databasePath(name) + "/delete", Cancel: databasePath(name) + "?tab=settings"}
	case "restore":
		data.Confirm = &confirmation{Title: "Restore backup", Text: "Tables and other objects in " + file + " replace the current ones, with all of their data. Objects created after the backup are kept. Stop the applications that use " + name + " first.",
			Button: "Restore backup", Destructive: true, Action: databasePath(name) + "/backups/restore", Cancel: databasePath(name) + "?tab=backups", Fields: map[string]string{"file": file}}
	case "delete-backup":
		database, err := h.databases.Database(r.Context(), name)
		if err == nil {
			data.Confirm = confirmBackupDeletion(database.Provider, name, file, databasePath(name)+"?tab=backups")
		}
	}
	h.writeDatabase(w, r, http.StatusOK, data, name, tab)
}

func (h *Handler) writeDatabase(w http.ResponseWriter, r *http.Request, status int, data page, name, tab string) {
	ctx := r.Context()
	database, err := h.databases.Database(ctx, name)
	if errors.Is(err, application.ErrManagedDatabaseNotFound) {
		http.NotFound(w, r)
		return
	}
	engines, enginesErr := h.databases.List(ctx)
	connections, connectionsErr := h.databases.Connections(ctx, name)
	backups, backupsErr := h.databases.Backups(database.Provider, name)
	schedules, schedulesErr := h.databases.Schedules(ctx)
	if err := errors.Join(err, enginesErr, connectionsErr, backupsErr, schedulesErr); err != nil {
		h.fail(w, "read database", err)
		return
	}
	if !slices.Contains([]string{"connection", "backups", "settings"}, tab) {
		tab = "connection"
	}
	result := &databasePage{ManagedDatabase: database, Tab: tab, Connections: connections, Backups: backups, Schedule: databases.DefaultSchedule(), Weekdays: application.BackupWeekdays()}
	if schedule, exists := schedules[database.ID]; exists {
		result.Schedule = schedule
	}
	for _, engine := range engines {
		if engine.ID == database.Provider {
			result.Engine = engine
		}
	}
	data.Title, data.Active, data.Database = name, "databases", result
	h.writePage(w, r, status, "database.html", data)
}

func (h *Handler) deleteDatabase(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	name := r.PathValue("name")
	if err := h.databases.Delete(r.Context(), name); err != nil {
		status, message := h.databaseError("delete database", err)
		h.writeDatabase(w, r, status, page{Error: message}, name, "settings")
		return
	}
	http.Redirect(w, r, "/databases?done=deleted", http.StatusSeeOther)
}

func (h *Handler) runBackup(w http.ResponseWriter, r *http.Request) {
	h.startDatabaseJob(w, r, "start backup", h.databases.StartBackup)
}

func (h *Handler) restoreBackup(w http.ResponseWriter, r *http.Request) {
	h.startDatabaseJob(w, r, "start restore", func(ctx context.Context, name string) error {
		return h.databases.StartRestore(ctx, name, r.PostForm.Get("file"))
	})
}

func (h *Handler) startDatabaseJob(w http.ResponseWriter, r *http.Request, action string, start func(ctx context.Context, name string) error) {
	if !h.validForm(w, r) {
		return
	}
	name := r.PathValue("name")
	if err := start(r.Context(), name); err != nil {
		status, message := h.databaseError(action, err)
		h.writeDatabase(w, r, status, page{Error: message}, name, "backups")
		return
	}
	http.Redirect(w, r, "/database-progress?database="+url.QueryEscape(name), http.StatusSeeOther)
}

func (h *Handler) saveBackupSchedule(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	form := r.PostForm
	number := func(name string) int {
		value, err := strconv.Atoi(strings.TrimSpace(form.Get(name)))
		if err != nil {
			// Validation rejects negative numbers.
			return -1
		}
		return value
	}
	input := application.BackupScheduleInput{Enabled: form.Get("enabled") == "on", ScheduleType: form.Get("schedule_type"), Hour: number("hour"), Minute: number("minute"),
		Weekday: form.Get("weekday"), RetentionDays: number("retention_days")}
	name := r.PathValue("name")
	if err := h.databases.SaveSchedule(r.Context(), name, input); err != nil {
		status, message := h.databaseError("save backup schedule", err)
		h.writeDatabase(w, r, status, page{Error: message}, name, "backups")
		return
	}
	http.Redirect(w, r, databasePath(name)+"?tab=backups&done=schedule", http.StatusSeeOther)
}

func (h *Handler) downloadBackup(w http.ResponseWriter, r *http.Request) {
	name, fileName := r.PathValue("name"), r.PathValue("file")
	file, err := h.databases.OpenBackup(r.PathValue("engine"), name, fileName)
	if err != nil {
		if status, message := databaseMessage(err); message != "" {
			http.Error(w, message, status)
			return
		}
		h.fail(w, "open backup", err)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		h.fail(w, "open backup", err)
		return
	}
	// A large file takes longer than the server's usual limit.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(6 * time.Hour))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	// Both names consist of characters that need no quoting.
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+"-"+fileName+`"`)
	http.ServeContent(w, r, "", info.ModTime(), file)
}

func (h *Handler) deleteBackup(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	provider, name := r.PathValue("engine"), r.PathValue("name")
	database, databaseErr := h.databases.Database(r.Context(), name)
	exists := databaseErr == nil && database.Provider == provider
	if err := h.databases.DeleteBackup(r.Context(), provider, name, r.PostForm.Get("file")); err != nil {
		status, message := h.databaseError("delete backup", err)
		if exists {
			h.writeDatabase(w, r, status, page{Error: message}, name, "backups")
		} else {
			h.writeDatabases(w, r, status, page{Error: message}, databasesPage{Tab: "databases"})
		}
		return
	}
	next := "/databases?done=backup"
	if exists {
		next = databasePath(name) + "?tab=backups&done=backup"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// sqlWorkspace shows the tables of a database and an SQL editor.
func (h *Handler) sqlWorkspace(w http.ResponseWriter, r *http.Request) {
	h.writeWorkspace(w, r, http.StatusOK, page{Notice: databaseNotices[r.URL.Query().Get("done")]}, databaseui.Workspace{ImportOpen: r.URL.Query().Get("import") == "1"}, nil)
}

// writeWorkspace loads the tables before run, which can use them.
func (h *Handler) writeWorkspace(w http.ResponseWriter, r *http.Request, status int, data page, workspace databaseui.Workspace, run func(*databaseui.Workspace)) {
	name := r.PathValue("name")
	database, err := h.databases.Database(r.Context(), name)
	if errors.Is(err, application.ErrManagedDatabaseNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.fail(w, "read database", err)
		return
	}
	workspace.Name, workspace.Path = name, databasePath(name)+"/sql"
	workspace.MySQL = database.Provider != application.ManagedDatabaseProviderPostgres
	if workspace.Schemas, err = h.databases.Schemas(r.Context(), name); err != nil {
		workspace.Error = "The tables could not be read. Check that the database engine is running."
		h.logger.Error("read database tables", "error", err)
	} else if run != nil {
		run(&workspace)
	}
	if r.Header.Get("HX-Request") == "true" {
		h.write(w, http.StatusOK, "database-query-result", workspace)
		return
	}
	workspace.CSRFToken = h.sessions.CSRFToken(w, r)
	data.Title, data.Active, data.Workspace = "SQL workspace of "+name, "databases", &workspace
	data.WorkspaceDatabase = &databaseRow{ManagedDatabase: database, Engine: engineName(database.Provider)}
	h.writePage(w, r, status, "database-sql.html", data)
}

func (h *Handler) runQuery(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if !h.validForm(w, r) {
		return
	}
	workspace := databaseui.Workspace{SQL: r.PostForm.Get("sql")}
	h.writeWorkspace(w, r, http.StatusOK, page{}, workspace, func(workspace *databaseui.Workspace) {
		if r.PostForm.Get("action") == "show-data" {
			workspace.SQL = tableSQL(workspace.Schemas, r.PostForm.Get("schema"), r.PostForm.Get("table"))
		}
		result, err := h.databases.Query(r.Context(), workspace.Name, workspace.SQL)
		if err != nil {
			workspace.Error = "The query failed: " + err.Error() + "."
			return
		}
		workspace.Result = &result
	})
}

func tableSQL(schemas []application.DatabaseSchema, schema, table string) string {
	for _, s := range schemas {
		for _, t := range s.Tables {
			if s.Name == schema && t.Name == table {
				return t.SQL
			}
		}
	}
	return ""
}

func (h *Handler) importDump(w http.ResponseWriter, r *http.Request) {
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(10 * time.Minute))
	_ = controller.SetWriteDeadline(time.Now().Add(25 * time.Minute))
	r.Body = http.MaxBytesReader(w, r.Body, application.DatabaseDumpMaxBytes+1<<20)
	err := r.ParseMultipartForm(2 << 20)
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	if err != nil {
		http.Error(w, "Choose a dump file up to 32 MiB.", http.StatusBadRequest)
		return
	}
	if !h.sessions.ValidCSRF(r) {
		http.Error(w, "This page expired. Refresh it and try again.", http.StatusForbidden)
		return
	}
	name := r.PathValue("name")
	message := "Confirm that the import can change existing objects and data."
	if r.PostForm.Get("confirm") == "1" {
		file, _, err := r.FormFile("dump")
		if err != nil {
			message = "Choose a dump file."
		} else {
			defer file.Close()
			err = h.databases.Import(r.Context(), name, file)
			if err == nil {
				http.Redirect(w, r, databasePath(name)+"/sql?done=imported", http.StatusSeeOther)
				return
			}
			if _, message = databaseMessage(err); message == "" {
				message = "The import failed. Check the format, the version, conflicting objects, and that the dump uses only this database."
			}
		}
	}
	h.writeWorkspace(w, r, http.StatusUnprocessableEntity, page{}, databaseui.Workspace{ImportOpen: true, ImportError: message}, nil)
}
