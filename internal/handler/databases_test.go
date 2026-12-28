package handler

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"redlaunch/internal/application"
)

type fakeManagedDatabases struct {
	cluster          application.ManagedDatabaseCluster
	databases        []application.ManagedDatabase
	users            []application.ManagedDatabaseUserDetail
	backup           application.BackupDetails
	enableInput      application.ManagedDatabaseEnableInput
	enableCalls      int
	createdDB        string
	createdOwner     string
	credentials      *application.ManagedDatabaseCredentials
	droppedDB        string
	createdUser      string
	deletedUser      string
	passwordUser     string
	permsUser        string
	engines          []application.ManagedDatabaseEngine
	createdProvider  string
	progressCalls    int
	engineActions    []string
	userErr          error
	backupErr        error
	backupDetailsErr error
	listErr          error
	grants           []string
	backupAction     string
	backupDatabase   string
	backupFile       string
	connections      []application.ManagedDatabaseConnection
	connectionsErr   error
	connectionDB     string
}

func (f *fakeManagedDatabases) GetCluster(context.Context) (application.ManagedDatabaseCluster, error) {
	return f.cluster, nil
}
func (f *fakeManagedDatabases) IsEnabled(context.Context) (bool, error) {
	return f.cluster.Enabled, nil
}
func (f *fakeManagedDatabases) EnableCluster(_ context.Context, input application.ManagedDatabaseEnableInput) error {
	f.enableCalls++
	f.enableInput = input
	f.cluster = application.ManagedDatabaseCluster{Enabled: true, Provider: input.Provider, Version: input.Version, DefaultUser: input.DefaultUser}
	return nil
}
func (f *fakeManagedDatabases) DisableCluster(context.Context) error {
	f.cluster.Enabled = false
	return nil
}
func (f *fakeManagedDatabases) StartCluster(_ context.Context, provider string) error {
	f.engineActions = append(f.engineActions, "start:"+provider)
	return nil
}
func (f *fakeManagedDatabases) StopCluster(_ context.Context, provider string) error {
	f.engineActions = append(f.engineActions, "stop:"+provider)
	return nil
}
func (f *fakeManagedDatabases) RestartCluster(_ context.Context, provider string) error {
	f.engineActions = append(f.engineActions, "restart:"+provider)
	return nil
}

// GetEngines reports a running Postgres and, unless the test supplies its own
// engines, MariaDB and MySQL that have not been started yet.
func (f *fakeManagedDatabases) GetEngines(context.Context) ([]application.ManagedDatabaseEngine, error) {
	engines := f.engines
	if engines == nil {
		engines = []application.ManagedDatabaseEngine{
			{Provider: "postgres", Version: "17", Provisioned: true, Running: true, Status: "running", ContainerName: "redbolt-databases", ImageName: "postgres:17"},
			{Provider: "mariadb", Version: "11.4"},
			{Provider: "mysql", Version: "8.4"},
		}
	}
	engines = append([]application.ManagedDatabaseEngine(nil), engines...)
	for i := range engines {
		for _, database := range f.databases {
			if database.Provider == engines[i].Provider || (database.Provider == "" && engines[i].Provider == "postgres") {
				engines[i].Databases++
			}
		}
	}
	return engines, nil
}
func (f *fakeManagedDatabases) GetLogs(_ context.Context, provider string) (string, bool, error) {
	return "log " + provider, true, nil
}
func (f *fakeManagedDatabases) OpenLogs(_ context.Context, provider string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("log " + provider)), nil
}

// ListDatabases and ListUsers default the provider like the store does, so
// fixtures only name a provider when a test is about one.
func (f *fakeManagedDatabases) ListDatabases(context.Context) ([]application.ManagedDatabase, error) {
	databases := append([]application.ManagedDatabase(nil), f.databases...)
	for i := range databases {
		if databases[i].Provider == "" {
			databases[i].Provider = application.ManagedDatabaseProviderPostgres
		}
	}
	return databases, f.listErr
}
func (f *fakeManagedDatabases) CreateDatabase(_ context.Context, input application.ManagedDatabaseCreateInput) (application.ManagedDatabaseCreation, error) {
	name, err := application.ValidateManagedDatabaseName(input.Name)
	if err != nil {
		return application.ManagedDatabaseCreation{}, err
	}
	f.createdDB = name
	f.createdOwner = input.Owner
	f.createdProvider = input.Provider
	provider, err := application.ValidateManagedDatabaseEngine(input.Provider)
	if err != nil {
		return application.ManagedDatabaseCreation{}, err
	}
	return application.ManagedDatabaseCreation{ManagedDatabase: application.ManagedDatabase{Name: name, Owner: "redlaunch", Provider: provider}, Credentials: f.credentials}, nil
}
func (f *fakeManagedDatabases) CreateDatabaseWithProgress(ctx context.Context, input application.ManagedDatabaseCreateInput, progress func(stage, message string)) (application.ManagedDatabaseCreation, error) {
	f.progressCalls++
	progress("configuration", "")
	progress("start", "")
	return f.CreateDatabase(ctx, input)
}
func (f *fakeManagedDatabases) DropDatabase(_ context.Context, name string) error {
	f.droppedDB = name
	return nil
}
func (f *fakeManagedDatabases) ListUsers(context.Context) ([]application.ManagedDatabaseUserDetail, error) {
	users := append([]application.ManagedDatabaseUserDetail(nil), f.users...)
	for i := range users {
		if users[i].User.Provider == "" {
			users[i].User.Provider = application.ManagedDatabaseProviderPostgres
		}
	}
	return users, nil
}
func (f *fakeManagedDatabases) GetDatabaseConnections(_ context.Context, database string) ([]application.ManagedDatabaseConnection, error) {
	f.connectionDB = database
	return f.connections, f.connectionsErr
}
func (f *fakeManagedDatabases) CreateUser(_ context.Context, input application.ManagedDatabaseUserInput) error {
	if f.userErr != nil {
		return f.userErr
	}
	validated, err := application.ValidateManagedDatabaseUserInput(input)
	if err != nil {
		return err
	}
	f.createdUser = validated.Username
	return nil
}
func (f *fakeManagedDatabases) UpdateUserPassword(_ context.Context, username, _ string) error {
	f.passwordUser = username
	return f.userErr
}
func (f *fakeManagedDatabases) SetUserPermissions(_ context.Context, username string, databases []string) error {
	f.permsUser = username
	f.grants = databases
	return f.userErr
}
func (f *fakeManagedDatabases) DeleteUser(_ context.Context, username string) error {
	f.deletedUser = username
	return f.userErr
}
func (f *fakeManagedDatabases) GetBackupDetails(_ context.Context, name string) (application.BackupDetails, error) {
	return f.backup, f.backupDetailsErr
}
func (f *fakeManagedDatabases) UpdateBackupSchedule(context.Context, string, application.BackupScheduleInput) error {
	return f.backupErr
}
func (f *fakeManagedDatabases) RunBackupNow(_ context.Context, name string) (application.Backup, error) {
	f.backupAction = "run"
	f.backupDatabase = name
	return application.Backup{FileName: "backup-20240102-030405.000000000Z.sql"}, f.backupErr
}
func (f *fakeManagedDatabases) RestoreBackup(_ context.Context, name, file string) error {
	f.backupAction = "restore"
	f.backupDatabase = name
	f.backupFile = file
	return f.backupErr
}
func (f *fakeManagedDatabases) DeleteBackup(_ context.Context, name, file string) error {
	f.backupAction = "delete"
	f.backupDatabase = name
	f.backupFile = file
	return f.backupErr
}
func (f *fakeManagedDatabases) OpenBackup(_ context.Context, _, file string) (io.ReadCloser, application.Backup, error) {
	return io.NopCloser(strings.NewReader("dump")), application.Backup{FileName: file}, nil
}

func newDatabasesTestHandler(t *testing.T, fake *fakeManagedDatabases) *Handler {
	t.Helper()
	h, err := NewForTests(nil, fakeSetupManagerForDatabases(), fake)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func fakeSetupManagerForDatabases() setupManager {
	return &fakeSetup{ready: true}
}

type fakeSetup struct{ ready bool }

func (f *fakeSetup) NeedsSetup() (bool, error)               { return !f.ready, nil }
func (f *fakeSetup) Setup(context.Context, bool, bool) error { return nil }

func databasesRequest(t *testing.T, h *Handler, method, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rr := httptest.NewRecorder()
	// Bypass auth/CSRF wrappers by calling the handler method through Routes
	// would require login; instead call the method via the mux with a
	// test-only handler that skips auth by using NewForTests defaults.
	// NewForTests leaves authentication nil, and withAuthentication allows
	// unauthenticated access in tests.
	h.Routes().ServeHTTP(rr, req)
	return rr
}

func TestDatabasesDisabledShowsEnableSwitch(t *testing.T) {
	fake := &fakeManagedDatabases{}
	h := newDatabasesTestHandler(t, fake)
	rr := databasesRequest(t, h, "GET", "/databases", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Enable managed databases") {
		t.Fatalf("disabled page missing switch, body excerpt: %.200s", body)
	}
	if !strings.Contains(body, `href="/databases"`) {
		t.Fatalf("nav missing databases link")
	}
	if !strings.Contains(body, `<img src="/static/managed-databases.svg" alt="" width="320" height="300">`) {
		t.Fatal("disabled page missing the decorative database illustration")
	}
}

func TestDatabasesVisualAssetsServed(t *testing.T) {
	h := newDatabasesTestHandler(t, &fakeManagedDatabases{})
	for _, asset := range []struct {
		path   string
		marker string
	}{
		{"/static/managed-databases.svg", `viewBox="0 0 320 300"`},
		{"/static/InterVariable.woff2", "wOF2"},
		{"/static/Inter-LICENSE.txt", "SIL OPEN FONT LICENSE"},
	} {
		t.Run(asset.path, func(t *testing.T) {
			rr := databasesRequest(t, h, http.MethodGet, asset.path, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("asset status = %d, want 200", rr.Code)
			}
			if !strings.Contains(rr.Body.String(), asset.marker) {
				t.Fatal("asset response missing expected format marker")
			}
		})
	}
}

func TestDatabasesEnabledShowsDashboard(t *testing.T) {
	fake := &fakeManagedDatabases{
		cluster:   application.ManagedDatabaseCluster{Enabled: true, Provider: "postgres", Version: "17", DefaultUser: "redlaunch"},
		databases: []application.ManagedDatabase{{Name: "app", Owner: "redlaunch"}},
		users: []application.ManagedDatabaseUserDetail{{
			User:      application.ManagedDatabaseUser{Username: "app"},
			Databases: []string{"app"},
		}},
	}
	h := newDatabasesTestHandler(t, fake)
	rr := databasesRequest(t, h, "GET", "/databases", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"Databases", "Users", "Backups", "Logs", "Settings"} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard missing %q", want)
		}
	}
}

func TestDatabasesNavBelowApplications(t *testing.T) {
	fake := &fakeManagedDatabases{}
	h := newDatabasesTestHandler(t, fake)
	rr := databasesRequest(t, h, "GET", "/databases", nil)
	body := rr.Body.String()
	apps := strings.Index(body, `href="/applications"`)
	dbs := strings.Index(body, `href="/databases"`)
	proxy := strings.Index(body, `href="/proxy"`)
	if apps < 0 || dbs < 0 || proxy < 0 {
		t.Fatal("nav links missing")
	}
	if !(apps < dbs && dbs < proxy) {
		t.Fatalf("databases nav order wrong: applications=%d databases=%d proxy=%d", apps, dbs, proxy)
	}
}

func TestDatabasesOverviewFiltersKeepTotals(t *testing.T) {
	fake := &fakeManagedDatabases{
		cluster: application.ManagedDatabaseCluster{Enabled: true, Version: "17"},
		databases: []application.ManagedDatabase{
			{Name: "app_production", Owner: "admin", CreatedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)},
			{Name: "app_staging", Owner: "developer"},
			{Name: "analytics", Owner: "admin"},
		},
	}
	h := newDatabasesTestHandler(t, fake)
	for _, test := range []struct {
		query string
		names []string
	}{
		{"", []string{"app_production", "app_staging", "analytics"}},
		{"?q=APP", []string{"app_production", "app_staging"}},
		{"?owner=admin", []string{"app_production", "analytics"}},
		{"?q=app&owner=admin", []string{"app_production"}},
		{"?q=missing", nil},
	} {
		t.Run(test.query, func(t *testing.T) {
			data, err := h.loadDatabasesPageData(context.Background(), mustParseDatabaseQuery(t, test.query))
			if err != nil {
				t.Fatal(err)
			}
			if len(data.Databases) != 3 {
				t.Fatal("filter changed overview total")
			}
			if len(data.VisibleDatabases) != len(test.names) {
				t.Fatalf("filtered databases = %v", data.VisibleDatabases)
			}
			for i, name := range test.names {
				if data.VisibleDatabases[i].Name != name {
					t.Fatalf("filtered database = %q, want %q", data.VisibleDatabases[i].Name, name)
				}
			}
			if strings.Join(data.DatabaseOwners, ",") != "admin,developer" {
				t.Fatalf("owners = %v", data.DatabaseOwners)
			}
		})
	}
	body := databasesRequest(t, h, "GET", "/databases?q=missing", nil).Body.String()
	if !strings.Contains(body, "No matching databases") {
		t.Fatal("missing filtered empty state")
	}
	body = databasesRequest(t, h, "GET", "/databases", nil).Body.String()
	for _, want := range []string{"Postgres <code>17</code>", "Oct 01, 2026", `datetime="2026-10-01T12:00:00Z"`, `href="/databases?tab=managed-backups&amp;database=app_production"`, `href="/databases?dialog=database-connection&amp;database=app_production"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("overview missing %q", want)
		}
	}
	if strings.Contains(body, "Connection details") || strings.Contains(body, "Healthy") {
		t.Fatal("overview contains unsupported connection or health widget")
	}
	if strings.Contains(body, `id="managed-users-summary-title"`) {
		t.Fatal("Databases tab still renders the Users & access summary widget")
	}
}

func TestDatabaseConnectionDialog(t *testing.T) {
	for _, test := range []struct {
		name       string
		options    []application.ManagedDatabaseConnection
		user       string
		wantURI    string
		wantSelect bool
	}{
		{"single user", []application.ManagedDatabaseConnection{{Username: "admin", URI: "postgresql://admin:PASSWORD@redbolt-databases:5432/production"}}, "", "postgresql://admin:PASSWORD@redbolt-databases:5432/production", false},
		{"multiple users", []application.ManagedDatabaseConnection{{Username: "admin", URI: "postgresql://admin:PASSWORD@redbolt-databases:5432/production"}, {Username: "reporter", URI: "postgresql://reporter:PASSWORD@redbolt-databases:5432/production"}}, "reporter", "postgresql://reporter:PASSWORD@redbolt-databases:5432/production", true},
		{"unknown user", []application.ManagedDatabaseConnection{{Username: "admin", URI: "postgresql://admin:PASSWORD@redbolt-databases:5432/production"}}, "unrelated", "postgresql://admin:PASSWORD@redbolt-databases:5432/production", false},
		{"no users", nil, "", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := newDatabasesTabsFixture()
			fake.connections = test.options
			h := newDatabasesTestHandler(t, fake)
			query := url.Values{"dialog": {"database-connection"}, "database": {"production"}, "user": {test.user}, "tab": {"managed-users"}}
			page := databasesRequest(t, h, http.MethodGet, "/databases?"+query.Encode(), nil)
			if page.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", page.Code)
			}
			body := page.Body.String()
			if !strings.Contains(body, `id="managed-database-connection-dialog"`) || !strings.Contains(body, `data-managed-dialog open>`) || !strings.Contains(body, `data-application-initial-tab="managed-databases"`) {
				t.Fatal("connection dialog is not open on the Databases tab")
			}
			if fake.connectionDB != "production" {
				t.Fatal("connection dialog read the wrong database")
			}
			if strings.Contains(body, `id="managed-connection-user"`) != test.wantSelect {
				t.Fatal("user selector should only appear for multiple options")
			}
			if test.wantSelect {
				for _, option := range test.options {
					if !strings.Contains(body, `data-connection-value="`+option.URI+`"`) {
						t.Fatal("user option did not preserve its connection string")
					}
				}
			}
			if test.wantURI != "" {
				if !strings.Contains(body, `value="`+test.wantURI+`" readonly`) || !strings.Contains(body, `data-copy-target="managed-connection-string"`) || !strings.Contains(body, "Replace PASSWORD") {
					t.Fatal("read-only connection template, clipboard button or password guidance missing")
				}
			} else if !strings.Contains(body, "No managed users have access to this database.") || strings.Contains(body, `data-copy-target="managed-connection-string"`) {
				t.Fatal("empty access list should show guidance without a copy button")
			}
			if fake.createdDB != "" || fake.passwordUser != "" || fake.createdUser != "" {
				t.Fatal("viewing connection details mutated a database or login")
			}
		})
	}
}

func TestDatabaseConnectionDialogRejectsUnknownDatabase(t *testing.T) {
	for _, name := range []string{"", "missing", "../outside", `"><script>alert(1)</script>`} {
		fake := newDatabasesTabsFixture()
		h := newDatabasesTestHandler(t, fake)
		query := url.Values{"dialog": {"database-connection"}, "database": {name}}
		body := databasesRequest(t, h, http.MethodGet, "/databases?"+query.Encode(), nil).Body.String()
		if strings.Contains(body, `id="managed-database-connection-dialog"`) || fake.connectionDB != "" {
			t.Fatal("unknown database opened a connection dialog or reached the connection service")
		}
		if !strings.Contains(body, "The database could not be found.") {
			t.Fatal("unknown database is missing an error message")
		}
	}
}

func TestDatabaseConnectionDialogFailureHidesInternalError(t *testing.T) {
	fake := newDatabasesTabsFixture()
	fake.connectionsErr = errors.New("internal-connection-error")
	h := newDatabasesTestHandler(t, fake)
	body := databasesRequest(t, h, http.MethodGet, "/databases?dialog=database-connection&database=production", nil).Body.String()
	if !strings.Contains(body, "The database connection details could not be read.") || strings.Contains(body, "internal-connection-error") || strings.Contains(body, `id="managed-database-connection-dialog"`) {
		t.Fatal("connection read failure did not render a safe error")
	}
}

func mustParseDatabaseQuery(t *testing.T, query string) url.Values {
	t.Helper()
	values, err := url.ParseQuery(strings.TrimPrefix(query, "?"))
	if err != nil {
		t.Fatal(err)
	}
	return values
}

func TestDatabasesOverviewEmptyAndUnavailable(t *testing.T) {
	fake := &fakeManagedDatabases{
		cluster: application.ManagedDatabaseCluster{Enabled: true, Version: "17"},
		engines: []application.ManagedDatabaseEngine{{Provider: "postgres", Version: "17", Provisioned: true}},
	}
	body := databasesRequest(t, newDatabasesTestHandler(t, fake), "GET", "/databases", nil).Body.String()
	for _, want := range []string{"No databases yet", "Create your first database to get started.", "No managed users yet.", "Unavailable"} {
		if !strings.Contains(body, want) {
			t.Fatalf("empty overview missing %q", want)
		}
	}
	if strings.Contains(body, "service-status-running\"><span class=\"status-dot\" aria-hidden=\"true\"></span>Running") {
		t.Fatal("unavailable engine advertised as running")
	}
}

func TestDatabasesOverviewEscapesFiltersAndResourceNames(t *testing.T) {
	value := `<script>alert("xss")</script>`
	fake := &fakeManagedDatabases{
		cluster:   application.ManagedDatabaseCluster{Enabled: true, Version: "17"},
		databases: []application.ManagedDatabase{{Name: value, Owner: value}},
		users:     []application.ManagedDatabaseUserDetail{{User: application.ManagedDatabaseUser{Username: value}}},
	}
	h := newDatabasesTestHandler(t, fake)
	for _, target := range []string{"/databases", "/databases?q=" + url.QueryEscape(value)} {
		body := databasesRequest(t, h, "GET", target, nil).Body.String()
		if strings.Contains(body, value) {
			t.Fatal("unescaped user input in database overview")
		}
		if !strings.Contains(body, "&lt;script&gt;") {
			t.Fatal("missing escaped input")
		}
	}
}

func TestDatabasesOverviewDialogsHaveHTTPFallbacks(t *testing.T) {
	h := newDatabasesTestHandler(t, &fakeManagedDatabases{cluster: application.ManagedDatabaseCluster{Enabled: true}})
	body := databasesRequest(t, h, "GET", "/databases?disable=1", nil).Body.String()
	start := strings.Index(body, `<dialog class="application-dialog" id="managed-database-disable-dialog"`)
	if start < 0 {
		t.Fatal("missing dialog")
	}
	end := strings.Index(body[start:], "</dialog>")
	dialog := body[start : start+end]
	if !strings.Contains(dialog, " open>") || !strings.Contains(dialog, `method="post" action="/databases/disable"`) || !strings.Contains(dialog, `name="csrf_token"`) || !strings.Contains(dialog, `data-managed-dialog-close`) {
		t.Fatal("disable dialog missing fallback, POST form, CSRF or cancel")
	}
}

func TestDatabasesInlineCreateFormHasHTTPFallback(t *testing.T) {
	h := newDatabasesTestHandler(t, &fakeManagedDatabases{cluster: application.ManagedDatabaseCluster{Enabled: true}})
	body := databasesRequest(t, h, "GET", "/databases?create=1", nil).Body.String()
	start := strings.Index(body, `<section class="service-widget databases-create"`)
	if start < 0 {
		t.Fatal("create form is not rendered inline")
	}
	form := body[start : start+strings.Index(body[start:], "</section>")]
	for _, want := range []string{`method="post" action="/databases/create"`, `name="csrf_token"`, `name="provider"`, `name="name"`, `name="owner"`, `>Cancel</a>`} {
		if !strings.Contains(form, want) {
			t.Fatalf("create form missing %q", want)
		}
	}
	if strings.Contains(body, "managed-database-create-dialog") {
		t.Fatal("create form is still offered as a dialog")
	}
}

func TestDatabasesOverviewRecognizesStoppedContainer(t *testing.T) {
	for _, status := range []string{"stopped", "exited", "Exited (0) 2 minutes ago"} {
		t.Run(status, func(t *testing.T) {
			fake := &fakeManagedDatabases{
				cluster: application.ManagedDatabaseCluster{Enabled: true},
				engines: []application.ManagedDatabaseEngine{{Provider: "postgres", Version: "17", Provisioned: true, Status: status}},
			}
			body := databasesRequest(t, newDatabasesTestHandler(t, fake), "GET", "/databases", nil).Body.String()
			if !strings.Contains(body, `<span class="status-dot" aria-hidden="true"></span>Stopped</span>`) {
				t.Fatal("stopped container missing accurate overview status")
			}
		})
	}
}

func newDatabasesTabsFixture() *fakeManagedDatabases {
	return &fakeManagedDatabases{
		cluster:   application.ManagedDatabaseCluster{Enabled: true, Provider: "postgres", Version: "17", DefaultUser: "admin"},
		databases: []application.ManagedDatabase{{Name: "production", Owner: "admin"}, {Name: "analytics", Owner: "reporter"}},
		users:     []application.ManagedDatabaseUserDetail{{User: application.ManagedDatabaseUser{Username: "admin"}}, {User: application.ManagedDatabaseUser{Username: "reporter"}, Databases: []string{"analytics"}}},
		backup:    application.BackupDetails{Schedule: application.BackupSchedule{ScheduleType: "daily", Hour: 2, RetentionDays: 7}, Backups: []application.Backup{{FileName: "backup-20261004-020000.sql", CreatedAt: time.Date(2026, 10, 4, 2, 0, 0, 0, time.UTC), SizeBytes: 4096}}},
	}
}

func databasesPostWithCSRF(h *Handler, target string, form url.Values) *httptest.ResponseRecorder {
	form.Set("csrf_token", pageToken(h))
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: pageToken(h)})
	rr := httptest.NewRecorder()
	h.Routes().ServeHTTP(rr, req)
	return rr
}

func TestDatabasesTabsRenderSelectionWithoutJavaScript(t *testing.T) {
	h := newDatabasesTestHandler(t, newDatabasesTabsFixture())
	for _, tab := range []string{"managed-users", "managed-backups", "managed-settings"} {
		t.Run(tab, func(t *testing.T) {
			body := databasesRequest(t, h, "GET", "/databases?tab="+tab, nil).Body.String()
			marker := `id="` + tab + `-panel" role="tabpanel" aria-labelledby="` + tab + `-tab" tabindex="0">`
			if !strings.Contains(body, marker) {
				t.Fatal("requested tab is not visible in server HTML")
			}
			if !strings.Contains(body, `data-application-initial-tab="`+tab+`"`) {
				t.Fatal("missing initial selection for tab script")
			}
		})
	}
	body := databasesRequest(t, h, "GET", "/databases?tab=unknown", nil).Body.String()
	if !strings.Contains(body, `data-application-initial-tab="managed-databases"`) {
		t.Fatal("unknown tab did not fall back to overview")
	}
}

func TestDatabasesUserSearchAndAccessSelection(t *testing.T) {
	h := newDatabasesTestHandler(t, newDatabasesTabsFixture())
	data, err := h.loadDatabasesPageData(context.Background(), url.Values{"tab": {"managed-users"}, "user_q": {"REPORT"}, "user": {"reporter"}, "dialog": {"user-permissions"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(data.VisibleUsers) != 1 || data.VisibleUsers[0].User.Username != "reporter" || len(data.Users) != 2 {
		t.Fatal("user search changed totals or missed case-insensitive match")
	}
	if data.AccessChoices[0].Checked || !data.AccessChoices[1].Checked {
		t.Fatal("access dialog does not reflect user's database grants")
	}
	for _, choice := range data.CreateAccessChoices {
		if choice.Checked {
			t.Fatal("new user inherited another user's grants")
		}
	}
	body := databasesRequest(t, h, "GET", "/databases?tab=managed-users", nil).Body.String()
	if strings.Contains(body, `aria-label="Delete user admin"`) {
		t.Fatal("default user has a delete action")
	}
	if !strings.Contains(body, `aria-label="Delete user reporter"`) {
		t.Fatal("ordinary user missing delete action")
	}
}

func TestDatabasesActionDialogsOnlySelectKnownResources(t *testing.T) {
	fake := newDatabasesTabsFixture()
	h := newDatabasesTestHandler(t, fake)
	for _, test := range []struct{ query, id, post string }{
		{"dialog=user-password&user=reporter", "managed-user-action-dialog", "/databases/users/password"},
		{"dialog=user-permissions&user=reporter", "managed-user-action-dialog", "/databases/users/permissions"},
		{"dialog=user-delete&user=reporter", "managed-user-action-dialog", "/databases/users/delete"},
		{"dialog=backup-restore&database=production&backup_file=backup-20261004-020000.sql", "managed-backup-action-dialog", "/databases/backups/restore"},
		{"dialog=backup-delete&database=production&backup_file=backup-20261004-020000.sql", "managed-backup-action-dialog", "/databases/backups/delete"},
		{"dialog=cluster-stop", "managed-cluster-action-dialog", "/databases/stop"},
		{"dialog=cluster-restart", "managed-cluster-action-dialog", "/databases/restart"},
	} {
		t.Run(test.query, func(t *testing.T) {
			body := databasesRequest(t, h, "GET", "/databases?"+test.query, nil).Body.String()
			start := strings.Index(body, `<dialog class="application-dialog" id="`+test.id+`"`)
			if start < 0 {
				t.Fatal("confirmation dialog missing")
			}
			end := strings.Index(body[start:], "</dialog>")
			dialog := body[start : start+end]
			if !strings.Contains(dialog, " open>") || !strings.Contains(dialog, `action="`+test.post+`"`) || !strings.Contains(dialog, `name="csrf_token"`) {
				t.Fatal("missing native dialog, confirmed POST action or CSRF token")
			}
		})
	}
	for _, query := range []string{"dialog=user-delete&user=missing", "dialog=backup-delete&backup_file=missing.sql", "dialog=unsupported"} {
		body := databasesRequest(t, h, "GET", "/databases?"+query, nil).Body.String()
		if strings.Contains(body, `id="managed-user-action-dialog"`) || strings.Contains(body, `id="managed-backup-action-dialog"`) {
			t.Fatal("action dialog selected an unknown resource")
		}
	}
	if fake.deletedUser != "" || fake.passwordUser != "" || fake.backupAction != "" {
		t.Fatal("GET confirmation mutated a resource")
	}
}

func TestDatabasesNoticesDoNotReplaceErrors(t *testing.T) {
	h := newDatabasesTestHandler(t, newDatabasesTabsFixture())
	for _, test := range []struct {
		name, query string
		wantError   bool
	}{
		{"no notice", "", false},
		{"unknown notice", "?notice=unsupported", false},
		{"missing user", "?dialog=user-delete&user=missing", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			page := databasesRequest(t, h, http.MethodGet, "/databases"+test.query, nil)
			if page.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", page.Code)
			}
			body := page.Body.String()
			if strings.Contains(body, "data-toast-notice") {
				t.Fatal("page without a success notice rendered a success toast")
			}
			if strings.Contains(body, `class="application-alert" role="alert"`) != test.wantError {
				t.Fatal("page rendered an unexpected error state")
			}
		})
	}
}

func TestDatabasesActionsStayOnOwningTab(t *testing.T) {
	for _, test := range []struct {
		target, tab, notice string
		form                url.Values
	}{
		{"/databases/users/create", "managed-users", "user-created", url.Values{"username": {"new_user"}, "password": {"disposable-test-password"}, "databases": {"production", "analytics"}}},
		{"/databases/users/password", "managed-users", "password-updated", url.Values{"username": {"reporter"}, "password": {"disposable-test-password"}}},
		{"/databases/users/permissions", "managed-users", "permissions-updated", url.Values{"username": {"reporter"}, "databases": {"production", "analytics"}}},
		{"/databases/users/delete", "managed-users", "user-deleted", url.Values{"username": {"reporter"}}},
		{"/databases/backups/schedule", "managed-backups", "schedule-saved", url.Values{"database": {"production"}, "enabled": {"on"}, "schedule_type": {"weekly"}, "weekday": {"monday"}, "hour": {"2"}, "minute": {"15"}, "retention_days": {"7"}}},
		{"/databases/backups/run", "managed-backups", "backup-created", url.Values{"database": {"production"}}},
		{"/databases/backups/restore", "managed-backups", "backup-restored", url.Values{"database": {"production"}, "backup_file": {"backup-20261004-020000.sql"}}},
		{"/databases/backups/delete", "managed-backups", "backup-deleted", url.Values{"database": {"production"}, "backup_file": {"backup-20261004-020000.sql"}}},
		{"/databases/start", "managed-settings", "start", url.Values{}},
		{"/databases/stop", "managed-settings", "stop", url.Values{}},
		{"/databases/restart", "managed-settings", "restart", url.Values{}},
	} {
		t.Run(test.target, func(t *testing.T) {
			fake := newDatabasesTabsFixture()
			h := newDatabasesTestHandler(t, fake)
			rr := databasesPostWithCSRF(h, test.target, test.form)
			if rr.Code != http.StatusSeeOther {
				t.Fatalf("status = %d, want 303", rr.Code)
			}
			location, err := url.Parse(rr.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if location.Query().Get("tab") != test.tab || location.Query().Get("notice") != test.notice || location.Query().Get("database") != test.form.Get("database") {
				t.Fatalf("incorrect redirect: %s", location)
			}
			page := databasesRequest(t, h, http.MethodGet, location.String(), nil)
			if page.Code != http.StatusOK {
				t.Fatalf("redirected page status = %d, want 200", page.Code)
			}
			body := page.Body.String()
			for _, want := range []string{`class="toast-stack"`, `class="toast toast-complete" data-toast-notice role="status"`, `aria-label="Dismiss notification"`, `src="/static/toasts.js"`} {
				if !strings.Contains(body, want) {
					t.Fatalf("success page missing %q", want)
				}
			}
			if strings.Contains(body, `class="application-alert"`) {
				t.Fatal("successful action rendered an error alert")
			}
			if test.notice == "schedule-saved" && !strings.Contains(body, "Backup schedule saved.") {
				t.Fatal("backup schedule success message missing")
			}
			if test.target == "/databases/users/permissions" && strings.Join(fake.grants, ",") != "production,analytics" {
				t.Fatal("checkbox values lost during access update")
			}
			if test.target == "/databases/backups/restore" && (fake.backupFile != test.form.Get("backup_file") || fake.backupDatabase != "production") {
				t.Fatal("restore targeted the wrong backup")
			}
		})
	}
}

func TestDatabasesUserErrorKeepsDialogWithoutPassword(t *testing.T) {
	fake := newDatabasesTabsFixture()
	fake.userErr = application.ErrManagedDatabaseUserAlreadyExists
	h := newDatabasesTestHandler(t, fake)
	password := "never-echo-this-test-password"
	rr := databasesPostWithCSRF(h, "/databases/users/create", url.Values{"username": {"reporter"}, "password": {password}, "databases": {"analytics"}})
	body := rr.Body.String()
	if rr.Code != http.StatusBadRequest || !strings.Contains(body, "A user with this name already exists.") || !strings.Contains(body, `data-application-initial-tab="managed-users"`) || !strings.Contains(body, `data-managed-dialog open`) {
		t.Fatal("validation error lost the user dialog")
	}
	if strings.Contains(body, password) {
		t.Fatal("password echoed after validation error")
	}
	if !strings.Contains(body, `name="databases" value="analytics" checked`) {
		t.Fatal("selected access lost after creation error")
	}
}

func TestDatabasesBackupErrorKeepsScheduleAndUnavailableState(t *testing.T) {
	fake := newDatabasesTabsFixture()
	h := newDatabasesTestHandler(t, fake)
	rr := databasesPostWithCSRF(h, "/databases/backups/schedule", url.Values{"database": {"production"}, "enabled": {"on"}, "schedule_type": {"weekly"}, "weekday": {"monday"}, "hour": {"4"}, "minute": {"15"}, "retention_days": {"0"}})
	body := rr.Body.String()
	if rr.Code != http.StatusBadRequest || !strings.Contains(body, "The backup schedule is invalid.") || !strings.Contains(body, `name="hour" type="number" min="0" max="23" value="4"`) || !strings.Contains(body, `value="monday" selected`) {
		t.Fatal("invalid schedule lost entered values or error")
	}
	fake.backupDetailsErr = application.ErrBackupScheduleNotFound
	body = databasesRequest(t, h, "GET", "/databases?tab=managed-backups&database=production", nil).Body.String()
	if !strings.Contains(body, "Backup details are unavailable") {
		t.Fatal("missing unavailable backup state")
	}
}

func TestDatabasesNewFormsRejectMissingCSRF(t *testing.T) {
	fake := newDatabasesTabsFixture()
	h := newDatabasesTestHandler(t, fake)
	for _, target := range []string{"/databases/users/create", "/databases/users/permissions", "/databases/users/password", "/databases/backups/restore", "/databases/backups/delete", "/databases/stop"} {
		rr := databasesRequest(t, h, "POST", target, url.Values{"username": {"reporter"}, "database": {"production"}, "backup_file": {"backup-20261004-020000.sql"}})
		if rr.Code != http.StatusForbidden {
			t.Fatalf("%s status = %d, want 403", target, rr.Code)
		}
	}
	if fake.createdUser != "" || fake.permsUser != "" || fake.passwordUser != "" || fake.backupAction != "" {
		t.Fatal("unprotected form mutated resources")
	}
}

func TestDatabasesPasswordAndBackupFailuresKeepSafeDialogContext(t *testing.T) {
	fake := newDatabasesTabsFixture()
	fake.userErr = application.ErrDatabaseServiceNotRunning
	fake.backupErr = application.ErrBackupServiceNotRunning
	h := newDatabasesTestHandler(t, fake)
	rr := databasesPostWithCSRF(h, "/databases/users/password", url.Values{"username": {"reporter"}, "password": {"never-echo-password"}})
	body := rr.Body.String()
	if rr.Code != http.StatusConflict || strings.Contains(body, "never-echo-password") || !strings.Contains(body, `id="managed-user-action-dialog"`) || !strings.Contains(body, `name="username" value="reporter"`) {
		t.Fatal("password error lost safe dialog context")
	}
	rr = databasesPostWithCSRF(h, "/databases/backups/restore", url.Values{"database": {"production"}, "backup_file": {"backup-20261004-020000.sql"}})
	body = rr.Body.String()
	if rr.Code != http.StatusConflict || !strings.Contains(body, `id="managed-backup-action-dialog"`) || !strings.Contains(body, `name="backup_file" value="backup-20261004-020000.sql"`) {
		t.Fatal("backup failure lost selected restore dialog")
	}
}

func TestDatabasesDialogEscapesUserAndBackupNames(t *testing.T) {
	unsafe := `<img src=x onerror=alert(1)>`
	fake := newDatabasesTabsFixture()
	fake.users[1].User.Username = unsafe
	fake.backup.Backups[0].FileName = unsafe
	h := newDatabasesTestHandler(t, fake)
	for _, query := range []url.Values{
		{"dialog": {"user-password"}, "user": {unsafe}},
		{"dialog": {"backup-delete"}, "database": {"production"}, "backup_file": {unsafe}},
	} {
		body := databasesRequest(t, h, "GET", "/databases?"+query.Encode(), nil).Body.String()
		if strings.Contains(body, unsafe) || !strings.Contains(body, "&lt;img") {
			t.Fatal("unescaped name in action dialog")
		}
	}
}

func TestDatabasesCreationReturnsOneTimeMaskedCredentials(t *testing.T) {
	fake := newDatabasesTabsFixture()
	password := "disposable_generated_test_password"
	fake.credentials = &application.ManagedDatabaseCredentials{Username: "analytics", Password: password}
	h := newDatabasesTestHandler(t, fake)
	rr := databasesPostWithCSRF(h, "/databases/create", url.Values{"name": {"analytics"}, "owner": {""}})
	if rr.Code != http.StatusOK || rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("Location") != "" {
		t.Fatal("credentials must be in a non-cacheable response, never a redirect")
	}
	body := rr.Body.String()
	for _, expected := range []string{`id="managed-database-credentials-dialog"`, `data-managed-credentials open`, `type="password" value="` + password + `" readonly`, `aria-pressed="false"`, `data-copy-target="managed-created-password"`, `download="analytics.creds.env"`, "Download credentials", "Database created"} {
		if !strings.Contains(body, expected) {
			t.Fatal("credential confirmation is missing a required control")
		}
	}
	encoded := base64.StdEncoding.EncodeToString([]byte("POSTGRES_USER=\"analytics\"\nPOSTGRES_PASSWORD=" + password + "\n"))
	if !strings.Contains(body, `href="data:text/plain;charset=utf-8;base64,`+encoded+`"`) {
		t.Fatal("credential download does not contain the required env variables")
	}
	if fake.createdOwner != "" {
		t.Fatal("handler replaced empty username")
	}
	later := databasesRequest(t, h, "GET", "/databases", nil).Body.String()
	if strings.Contains(later, password) || strings.Contains(later, "managed-database-credentials-dialog") {
		t.Fatal("credentials were repeated on a subsequent request")
	}
}

func TestDatabasesCreationExistingUserRedirectsWithoutCredentials(t *testing.T) {
	fake := newDatabasesTabsFixture()
	h := newDatabasesTestHandler(t, fake)
	rr := databasesPostWithCSRF(h, "/databases/create", url.Values{"name": {"analytics"}, "owner": {"reporter"}})
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/databases?database=analytics&engine=postgres" || fake.createdOwner != "reporter" {
		t.Fatal("existing user creation did not keep its username and normal redirect")
	}
	if strings.Contains(rr.Body.String(), "managed-created-password") {
		t.Fatal("existing user received generated credentials")
	}
}

func TestDatabasesCreateFormHasNoDefaultUsername(t *testing.T) {
	h := newDatabasesTestHandler(t, newDatabasesTabsFixture())
	body := databasesRequest(t, h, "GET", "/databases?create=1", nil).Body.String()
	start := strings.Index(body, `<input id="managed-db-owner"`)
	if start < 0 {
		t.Fatal("username input is missing")
	}
	end := strings.Index(body[start:], ">")
	if strings.Contains(body[start:start+end], "value=") {
		t.Fatal("create form still supplies a default username")
	}
}

func TestDatabasesCredentialCreationRequiresCSRF(t *testing.T) {
	fake := newDatabasesTabsFixture()
	h := newDatabasesTestHandler(t, fake)
	rr := databasesRequest(t, h, "POST", "/databases/create", url.Values{"name": {"analytics"}})
	if rr.Code != http.StatusForbidden || fake.createdDB != "" {
		t.Fatal("credential creation bypassed CSRF protection")
	}
}

func TestDatabasesCreatedCredentialsSurviveOverviewFailure(t *testing.T) {
	fake := newDatabasesTabsFixture()
	fake.credentials = &application.ManagedDatabaseCredentials{Username: "Status page", Password: "disposable_generated_test_password"}
	fake.listErr = application.ErrManagedDatabaseNotFound
	h := newDatabasesTestHandler(t, fake)
	rr := databasesPostWithCSRF(h, "/databases/create", url.Values{"name": {"Status page"}})
	if rr.Code != http.StatusOK {
		t.Fatal("overview failure discarded creation confirmation")
	}
	body := rr.Body.String()
	if !strings.Contains(body, `download="Status page.creds.env"`) || !strings.Contains(body, `data-managed-credentials open`) {
		t.Fatal("one-time credentials were lost when overview refresh failed")
	}
	encoded := base64.StdEncoding.EncodeToString([]byte("POSTGRES_USER=\"Status page\"\nPOSTGRES_PASSWORD=" + fake.credentials.Password + "\n"))
	if !strings.Contains(body, encoded) {
		t.Fatal("credential env file failed to quote a username with spaces")
	}
}
