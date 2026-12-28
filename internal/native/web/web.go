// Package web contains the Redlaunch Native HTTP interface.
package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"

	"redlaunch/internal/application"
	"redlaunch/internal/auth"
	"redlaunch/internal/databaseui"
	"redlaunch/internal/metrics"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/databases"
	"redlaunch/internal/native/job"
	"redlaunch/internal/native/proxy"
	"redlaunch/internal/native/runtimes"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/update"
	"redlaunch/internal/oauth"
	"redlaunch/internal/version"
	"redlaunch/internal/webassets"
	"redlaunch/internal/websession"
)

//go:embed templates/*.html
var templateFiles embed.FS

// Proxy installs Caddy and publishes the panel.
type Proxy interface {
	Installed(context.Context) (bool, error)
	StartInstall(ctx context.Context, domain string) error
	Progress() (job.Progress, bool)
	Domain(context.Context) (string, error)
	SetDomain(ctx context.Context, domain string) error
	Routes(ctx context.Context, applicationID int64) ([]store.Route, error)
	SaveRoute(context.Context, store.Route) error
	DeleteRoute(ctx context.Context, applicationID, id int64) error
	Settings(ctx context.Context, applicationID int64) (own, defaults application.ProxySettings, err error)
	SaveSettings(ctx context.Context, applicationID int64, settings application.ProxySettings) error
}

// Metrics collects the dashboard's resource usage.
type Metrics interface {
	Collect(context.Context) (metrics.Snapshot, error)
}

// Config contains the required dependencies.
type Config struct {
	Authentication websession.Authentication
	Proxy          Proxy
	Metrics        Metrics
	Users          Users
	Updater        Updater
	Runtimes       Runtimes
	Applications   Applications
	Tokens         Tokens
	Connections    Connections
	Databases      Databases
	// PanelAddress is where API requests from this server go.
	PanelAddress string
	Logger       *slog.Logger
}

// Handler serves the panel.
type Handler struct {
	proxy        Proxy
	metrics      Metrics
	users        Users
	updater      Updater
	runtimes     Runtimes
	applications Applications
	tokens       Tokens
	connections  Connections
	databases    Databases
	panelAddress string
	logger       *slog.Logger
	templates    *template.Template
	sessions     *websession.Manager
	hostname     string
	address      string
}

// page contains the values used by the shared layout and one page body.
type page struct {
	Title     string
	Active    string
	CSRFToken string
	User      *auth.User
	Hostname  string
	Address   string
	Error     string
	Notice    string
	Domain    string
	Progress  *progress
	Metrics   metrics.Snapshot
	Version   version.Info

	Users      []application.UserAccount
	UserDialog userDialog

	Release     *update.Status
	UpdateError string

	Runtimes []runtimes.Overview
	Removal  *runtimeRemoval
	// RuntimeUsers lists the applications by "runtime/line".
	RuntimeUsers map[string]runtimeUsers

	Applications    []apps.Overview
	Sandbox         apps.Sandbox
	ApplicationForm applicationForm
	Application     *applicationPage
	ProxySettings   *proxySettingsPage
	Access          *access
	MCP             *mcpPage

	Databases   *databasesPage
	Database    *databasePage
	Engine      *enginePage
	Workspace   *databaseui.Workspace
	Credentials *databases.Credentials
	Confirm     *confirmation
	// WorkspaceDatabase is the database of Workspace.
	WorkspaceDatabase *databaseRow
}

// progress is the dialog that follows a background operation.
type progress struct {
	// State is "running", "complete", or "failed".
	State  string
	Title  string
	Stages []job.Stage
	// Error is shown under ErrorTitle after a failure.
	ErrorTitle, Error string
	// RetryMessage is shown while the panel cannot be reached.
	RetryMessage string
	// Content selects the page content behind the dialog.
	Content             string
	CloseURL, StatusURL string
}

// New creates the HTTP interface. It fails without authentication.
func New(config Config) (*Handler, error) {
	if config.Authentication == nil || !config.Authentication.Enabled() {
		return nil, errors.New("authentication is required")
	}
	if config.Proxy == nil || config.Metrics == nil || config.Users == nil || config.Updater == nil || config.Runtimes == nil || config.Applications == nil || config.Tokens == nil || config.Connections == nil || config.Databases == nil || config.PanelAddress == "" || config.Logger == nil {
		return nil, errors.New("proxy, metrics, users, updater, runtimes, applications, tokens, MCP connections, databases, panel address, and logger are required")
	}
	templates, err := template.New("native").Funcs(template.FuncMap{
		"percent":    func(value float64) string { return fmt.Sprintf("%.1f%%", max(value, 0)) },
		"size":       size,
		"fileSize":   func(bytes int64) string { return size(uint64(max(bytes, 0))) },
		"ratio":      ratio,
		"maxUpload":  func() int { return apps.MaxArchiveSize },
		"capitalize": func(word string) string { return strings.ToUpper(word[:1]) + word[1:] },
		"tab": func(current, id, label string) tabLink {
			return tabLink{ID: id, Label: label, Selected: current == id}
		},
		"variable": func(application, tab, name string) variableLink { return variableLink{application, tab, name} },
	}).ParseFS(templateFiles, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	if templates, err = templates.ParseFS(databaseui.Templates, "templates/*.html"); err != nil {
		return nil, fmt.Errorf("parse shared templates: %w", err)
	}
	if templates, err = templates.ParseFS(oauth.Templates, "templates/*.html"); err != nil {
		return nil, fmt.Errorf("parse shared templates: %w", err)
	}
	h := &Handler{proxy: config.Proxy, metrics: config.Metrics, users: config.Users, updater: config.Updater, runtimes: config.Runtimes, applications: config.Applications, tokens: config.Tokens, connections: config.Connections, databases: config.Databases, panelAddress: config.PanelAddress, logger: config.Logger, templates: templates, address: localAddress()}
	if h.hostname, err = os.Hostname(); err != nil {
		h.hostname = "Unavailable"
	}
	h.sessions, err = websession.New(websession.Config{
		Authentication: config.Authentication,
		Logger:         config.Logger,
		CookiePrefix:   "redlaunch_native",
		Domains:        h.domains,

		ExemptAuthentication: isAPIRequest,
		ExemptCSRF:           isAPIRequest,
		ExemptOrigin:         checksOwnOrigin,

		// The panel listens on loopback only, so a request for its public
		// hostname came through Caddy over HTTPS. Requests through an SSH
		// tunnel use localhost and plain HTTP.
		SecureRequest: func(r *http.Request) bool {
			domain, err := h.proxy.Domain(r.Context())
			return err == nil && domain != "" && websession.RequestUsesPublicHost(r, domain)
		},
		RenderLogin: func(w http.ResponseWriter, status int, login websession.LoginPage) {
			h.write(w, status, "login.html", login)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create session manager: %w", err)
	}
	return h, nil
}

// Routes returns the protected application handler.
func (h *Handler) Routes() (http.Handler, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /login", h.sessions.Login)
	mux.HandleFunc("POST /login", h.sessions.PasswordLogin)
	mux.HandleFunc("GET /auth/google", h.sessions.GoogleLogin)
	mux.HandleFunc("GET /auth/google/callback", h.sessions.GoogleCallback)
	mux.HandleFunc("POST /logout", h.sessions.Logout)
	mux.HandleFunc("GET /setup", h.setup)
	mux.HandleFunc("POST /setup", h.startSetup)
	mux.HandleFunc("GET /setup/status", h.setupStatus)
	mux.HandleFunc("GET /{$}", h.afterSetup(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
	}))
	mux.HandleFunc("GET /dashboard", h.afterSetup(h.dashboard))
	mux.HandleFunc("GET /dashboard/metrics", h.afterSetup(h.dashboardMetrics))
	mux.HandleFunc("GET /applications", h.afterSetup(h.applicationsPage))
	mux.HandleFunc("GET /applications/new", h.afterSetup(h.newApplication))
	mux.HandleFunc("POST /applications", h.afterSetup(h.createApplication))
	mux.HandleFunc("GET /applications/{name}", h.afterSetup(h.applicationPage))
	mux.HandleFunc("POST /applications/{name}/settings", h.afterSetup(h.updateApplication))
	mux.HandleFunc("POST /applications/{name}/restart", h.afterSetup(h.restartApplication))
	mux.HandleFunc("POST /applications/{name}/deploy", h.afterSetup(h.deployApplication))
	mux.HandleFunc("POST /applications/{name}/stop", h.afterSetup(h.stopApplication))
	mux.HandleFunc("POST /applications/{name}/delete", h.afterSetup(h.deleteApplication))
	mux.HandleFunc("POST /applications/{name}/variables", h.afterSetup(h.setVariable))
	mux.HandleFunc("POST /applications/{name}/variables/delete", h.afterSetup(h.deleteVariable))
	mux.HandleFunc("GET /applications/{name}/logs", h.afterSetup(h.downloadLogs))
	mux.HandleFunc("POST /applications/{name}/routes", h.afterSetup(h.saveRoute))
	mux.HandleFunc("POST /applications/{name}/routes/delete", h.afterSetup(h.deleteRoute))
	mux.HandleFunc("GET /applications/{name}/proxy", h.afterSetup(h.proxySettings))
	mux.HandleFunc("POST /applications/{name}/proxy", h.afterSetup(h.saveProxySettings))
	mux.HandleFunc("POST /applications/{name}/ssh-keys", h.afterSetup(h.createKey))
	mux.HandleFunc("POST /applications/{name}/ssh-keys/revoke", h.afterSetup(h.revokeKey))
	mux.HandleFunc("POST /applications/{name}/api-tokens", h.afterSetup(h.createToken))
	mux.HandleFunc("POST /applications/{name}/api-tokens/revoke", h.afterSetup(h.revokeToken))
	mux.HandleFunc("POST /settings/api-tokens", h.afterSetup(h.createToken))
	mux.HandleFunc("POST /settings/api-tokens/revoke", h.afterSetup(h.revokeToken))
	mux.HandleFunc("POST /api/v1/applications/{name}/restart", h.restartThroughAPI)
	mux.HandleFunc("POST /api/v1/applications/{name}/deploy", h.deployThroughAPI)
	mux.HandleFunc("GET /settings/proxy", h.afterSetup(h.proxySettings))
	mux.HandleFunc("POST /settings/proxy", h.afterSetup(h.saveProxySettings))
	mux.HandleFunc("GET /runtimes", h.afterSetup(h.runtimesPage))
	mux.HandleFunc("POST /runtimes/check", h.afterSetup(h.checkRuntimes))
	mux.HandleFunc("POST /runtimes/install", h.afterSetup(h.installRuntime))
	mux.HandleFunc("POST /runtimes/rollback", h.afterSetup(h.rollBackRuntime))
	mux.HandleFunc("POST /runtimes/default", h.afterSetup(h.setDefaultRuntime))
	mux.HandleFunc("POST /runtimes/default/clear", h.afterSetup(h.clearDefaultRuntime))
	mux.HandleFunc("POST /runtimes/remove", h.afterSetup(h.removeRuntime))
	mux.HandleFunc("POST /runtimes/restart", h.afterSetup(h.restartRuntimeApplications))
	mux.HandleFunc("GET /runtimes/progress", h.afterSetup(h.runtimeProgressPage))
	mux.HandleFunc("GET /runtimes/progress/status", h.afterSetup(h.runtimeStatus))
	mux.HandleFunc("GET /databases", h.afterSetup(h.databasesPage))
	mux.HandleFunc("POST /databases", h.afterSetup(h.createDatabase))
	mux.HandleFunc("GET /databases/{name}", h.afterSetup(h.databasePage))
	mux.HandleFunc("POST /databases/{name}/delete", h.afterSetup(h.deleteDatabase))
	mux.HandleFunc("GET /databases/{name}/sql", h.afterSetup(h.sqlWorkspace))
	mux.HandleFunc("POST /databases/{name}/sql/query", h.afterSetup(h.runQuery))
	mux.HandleFunc("POST /databases/{name}/sql/import", h.afterSetup(h.importDump))
	mux.HandleFunc("POST /databases/{name}/backups", h.afterSetup(h.runBackup))
	mux.HandleFunc("POST /databases/{name}/backups/schedule", h.afterSetup(h.saveBackupSchedule))
	mux.HandleFunc("POST /databases/{name}/backups/restore", h.afterSetup(h.restoreBackup))
	mux.HandleFunc("GET /database-backups/{engine}/{name}/{file}", h.afterSetup(h.downloadBackup))
	mux.HandleFunc("POST /database-backups/{engine}/{name}/delete", h.afterSetup(h.deleteBackup))
	mux.HandleFunc("POST /database-users", h.afterSetup(h.createDatabaseUser))
	mux.HandleFunc("POST /database-users/password", h.afterSetup(h.resetDatabasePassword))
	mux.HandleFunc("POST /database-users/access", h.afterSetup(h.setDatabaseAccess))
	mux.HandleFunc("POST /database-users/delete", h.afterSetup(h.deleteDatabaseUser))
	mux.HandleFunc("POST /database-engines/check", h.afterSetup(h.checkEngines))
	mux.HandleFunc("GET /database-engines/{engine}", h.afterSetup(h.enginePage))
	mux.HandleFunc("POST /database-engines/{engine}/{action}", h.afterSetup(h.changeEngine))
	mux.HandleFunc("GET /database-progress", h.afterSetup(h.databaseProgressPage))
	mux.HandleFunc("GET /database-progress/status", h.afterSetup(h.databaseStatus))
	mux.HandleFunc("GET /settings", h.afterSetup(h.settings))
	mux.HandleFunc("POST /settings/domain", h.afterSetup(h.saveDomain))
	mux.HandleFunc("POST /settings/mcp/revoke", h.afterSetup(h.revokeConnection))
	mux.HandleFunc("POST /settings/users", h.afterSetup(h.createUser))
	mux.HandleFunc("POST /settings/users/password", h.afterSetup(h.changePassword))
	mux.HandleFunc("POST /settings/users/delete", h.afterSetup(h.deleteUser))
	mux.HandleFunc("GET /settings/update", h.afterSetup(h.updateProgressPage))
	mux.HandleFunc("POST /settings/update", h.afterSetup(h.startUpdate))
	mux.HandleFunc("GET /settings/update/check", h.afterSetup(h.checkUpdate))
	mux.HandleFunc("GET /settings/update/status", h.afterSetup(h.updateStatus))
	h.registerMCP(mux)
	if err := webassets.Register(mux); err != nil {
		return nil, fmt.Errorf("mount static files: %w", err)
	}
	return h.sessions.Protect(mux), nil
}

// afterSetup sends the browser to first-run setup until it has completed.
func (h *Handler) afterSetup(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		installed, err := h.proxy.Installed(r.Context())
		if err != nil {
			h.fail(w, "read setup state", err)
			return
		}
		if !installed {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

func (h *Handler) setup(w http.ResponseWriter, r *http.Request) {
	installed, err := h.proxy.Installed(r.Context())
	if err != nil {
		h.fail(w, "read setup state", err)
		return
	}
	progress := h.setupProgress()
	if installed && progress == nil {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		return
	}
	if progress != nil && progress.State != "running" {
		// Finished jobs are shown by the status poll. A fresh visit starts over
		// after a failure and continues after success.
		if installed {
			http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
			return
		}
		progress = nil
	}
	h.writeSetup(w, r, http.StatusOK, page{Progress: progress})
}

func (h *Handler) startSetup(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	domain := r.PostForm.Get("domain")
	err := h.proxy.StartInstall(r.Context(), domain)
	switch {
	case err == nil, errors.Is(err, job.ErrRunning):
		h.writeSetup(w, r, http.StatusOK, page{Domain: domain, Progress: h.setupProgress()})
	case errors.Is(err, proxy.ErrDomainInvalid):
		h.writeSetup(w, r, http.StatusBadRequest, page{Domain: domain, Error: domainError})
	case errors.Is(err, proxy.ErrAlreadyInstalled):
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
	default:
		h.fail(w, "start setup", err)
	}
}

func (h *Handler) setupStatus(w http.ResponseWriter, r *http.Request) {
	progress := h.setupProgress()
	if progress == nil {
		http.NotFound(w, r)
		return
	}
	h.write(w, http.StatusOK, "progress", progress)
}

func (h *Handler) setupProgress() *progress {
	current, ok := h.proxy.Progress()
	if !ok {
		return nil
	}
	result := &progress{
		State: current.State, Title: "Setting up the server", Stages: current.Stages,
		RetryMessage: "The browser could not refresh the setup progress.",
		Content:      ".setup-shell", CloseURL: "/", StatusURL: "/setup/status",
	}
	switch current.State {
	case "complete":
		result.Title = "Setup complete"
	case "failed":
		result.Title = "Setup stopped"
		result.ErrorTitle, result.Error = "You can start setup again once the problem is fixed.", current.Err.Error()
	}
	return result
}

func (h *Handler) writeSetup(w http.ResponseWriter, r *http.Request, status int, data page) {
	data.Title, data.Active = "Setup", "setup"
	h.writePage(w, r, status, "setup.html", data)
}

func (h *Handler) dashboard(w http.ResponseWriter, r *http.Request) {
	h.writePage(w, r, http.StatusOK, "dashboard.html", h.dashboardPage(r))
}

func (h *Handler) dashboardMetrics(w http.ResponseWriter, r *http.Request) {
	h.write(w, http.StatusOK, "dashboard-metrics", h.dashboardPage(r))
}

func (h *Handler) dashboardPage(r *http.Request) page {
	data := page{Title: "Dashboard", Active: "dashboard"}
	var err error
	if data.Metrics, err = h.metrics.Collect(r.Context()); err != nil {
		h.logger.Error("collect metrics", "error", err)
		data.Error = "Server metrics are temporarily unavailable."
	}
	return data
}

func (h *Handler) settings(w http.ResponseWriter, r *http.Request) {
	domain, err := h.proxy.Domain(r.Context())
	if err != nil {
		h.fail(w, "read panel domain", err)
		return
	}
	h.writeSettings(w, r, http.StatusOK, page{Domain: domain, Notice: notices[r.URL.Query().Get("saved")], UserDialog: h.requestedUserDialog(r), Access: requestedAccess(r)})
}

var notices = map[string]string{
	"domain":     "The panel domain was saved.",
	"user":       "The user was created.",
	"password":   "The password was changed.",
	"deleted":    "The user was deleted.",
	"proxy":      "The proxy defaults were saved.",
	"connection": "The MCP connection was revoked.",
}

func (h *Handler) saveDomain(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	domain := r.PostForm.Get("domain")
	err := h.proxy.SetDomain(r.Context(), domain)
	switch {
	case err == nil:
		http.Redirect(w, r, "/settings?saved=domain", http.StatusSeeOther)
	case errors.Is(err, proxy.ErrDomainInvalid):
		h.writeSettings(w, r, http.StatusBadRequest, page{Domain: domain, Error: domainError})
	case errors.Is(err, proxy.ErrHostInUse):
		h.writeSettings(w, r, http.StatusBadRequest, page{Domain: domain, Error: "An application already uses this domain."})
	default:
		h.logger.Error("save panel domain", "error", err)
		h.writeSettings(w, r, http.StatusBadGateway, page{Domain: domain, Error: proxyRejected})
	}
}

func (h *Handler) writeSettings(w http.ResponseWriter, r *http.Request, status int, data page) {
	data.Title, data.Active, data.Version = "Settings", "settings", version.Current()
	var err error
	if data.Users, err = h.users.List(r.Context()); err != nil {
		h.fail(w, "list users", err)
		return
	}
	if data.Access, err = h.loadAccess(r.Context(), data.Access, apps.Overview{}); err != nil {
		h.fail(w, "read API tokens", err)
		return
	}
	if data.MCP, err = h.loadMCP(r.Context()); err != nil {
		h.fail(w, "read MCP connections", err)
		return
	}
	data.Confirm = requestedRevocation(r, data.MCP.Connections)
	h.writePage(w, r, status, "settings.html", data)
}

const domainError = "Enter a full domain name such as panel.example.com, or leave the field empty."

func (h *Handler) validForm(w http.ResponseWriter, r *http.Request) bool {
	if err := websession.ParseForm(w, r); err != nil {
		http.Error(w, "The request was invalid.", http.StatusBadRequest)
		return false
	}
	if !h.sessions.ValidCSRF(r) {
		http.Error(w, "This page expired. Refresh it and try again.", http.StatusForbidden)
		return false
	}
	return true
}

func (h *Handler) writePage(w http.ResponseWriter, r *http.Request, status int, name string, data page) {
	data.CSRFToken = h.sessions.CSRFToken(w, r)
	data.Hostname, data.Address = h.hostname, h.address
	if user, ok := websession.User(r.Context()); ok {
		data.User = &user
	}
	h.write(w, status, name, data)
}

func (h *Handler) write(w http.ResponseWriter, status int, name string, data any) {
	var body bytes.Buffer
	if err := h.templates.ExecuteTemplate(&body, name, data); err != nil {
		h.fail(w, "render "+name, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func (h *Handler) fail(w http.ResponseWriter, action string, err error) {
	h.logger.Error(action, "error", err)
	http.Error(w, "The request could not be completed. Check the panel log.", http.StatusInternalServerError)
}

func (h *Handler) domains(ctx context.Context) ([]application.RedlaunchDomain, error) {
	name, err := h.proxy.Domain(ctx)
	if err != nil || name == "" {
		return nil, err
	}
	return []application.RedlaunchDomain{{Name: name}}, nil
}

// localAddress returns the address used for outgoing traffic. Connecting a UDP
// socket selects a route without sending anything.
func localAddress() string {
	connection, err := net.Dial("udp", "192.0.2.1:9")
	if err != nil {
		return "Unavailable"
	}
	defer connection.Close()
	host, _, err := net.SplitHostPort(connection.LocalAddr().String())
	if err != nil {
		return "Unavailable"
	}
	return host
}

func ratio(used, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return min(float64(used)/float64(total)*100, 100)
}

func size(bytes uint64) string {
	units := strings.Fields("B KB MB GB TB PB")
	value, unit := float64(bytes), 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", bytes)
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}
