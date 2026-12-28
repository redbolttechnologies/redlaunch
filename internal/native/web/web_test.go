package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"redlaunch/internal/apitokens"
	"redlaunch/internal/application"
	"redlaunch/internal/auth"
	"redlaunch/internal/metrics"
	"redlaunch/internal/native/job"
	"redlaunch/internal/native/proxy"
	"redlaunch/internal/native/runtimes"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/update"
	"redlaunch/internal/users"
)

type fakeProxy struct {
	installed bool
	domain    string
	progress  *job.Progress
	err       error
	calls     []string
}

func (f *fakeProxy) Routes(_ context.Context, id int64) ([]store.Route, error) {
	return []store.Route{{ID: 4, ApplicationID: id, Host: "shop.example.com", Path: "/api", ServicePath: "/", Port: 20000}}, nil
}
func (f *fakeProxy) SaveRoute(_ context.Context, route store.Route) error {
	f.calls = append(f.calls, fmt.Sprintf("save %+v", route))
	return f.err
}
func (f *fakeProxy) DeleteRoute(_ context.Context, applicationID, id int64) error {
	f.calls = append(f.calls, fmt.Sprintf("delete %d %d", applicationID, id))
	return f.err
}
func (f *fakeProxy) Settings(context.Context, int64) (own, defaults application.ProxySettings, err error) {
	cache := `<i>"x`
	return application.ProxySettings{CacheControl: &cache}, defaults, nil
}
func (f *fakeProxy) SaveSettings(_ context.Context, id int64, settings application.ProxySettings) error {
	f.calls = append(f.calls, fmt.Sprintf("settings %d %+v", id, settings.BodyLimit))
	return f.err
}

func (f *fakeProxy) Installed(context.Context) (bool, error) { return f.installed, nil }
func (f *fakeProxy) Domain(context.Context) (string, error)  { return f.domain, nil }
func (f *fakeProxy) Progress() (job.Progress, bool) {
	if f.progress == nil {
		return job.Progress{}, false
	}
	return *f.progress, true
}
func (f *fakeProxy) StartInstall(_ context.Context, domain string) error {
	if f.err != nil {
		return f.err
	}
	f.domain = domain
	f.progress = &job.Progress{State: "running", Stages: []job.Stage{{Label: "Install Caddy", State: "active"}}}
	return nil
}
func (f *fakeProxy) SetDomain(_ context.Context, domain string) error {
	if f.err != nil {
		return f.err
	}
	f.domain = domain
	return nil
}

type fakeMetrics struct{}

func (fakeMetrics) Collect(context.Context) (metrics.Snapshot, error) {
	return metrics.Snapshot{CPUUsagePercent: 12.5, TopCPU: []metrics.Process{{PID: 7, Name: "<script>"}}}, nil
}

type fakeUpdater struct {
	started  string
	progress *update.Progress
	err      error
}

func (f *fakeUpdater) Check(context.Context) (update.Status, error) {
	return update.Status{Latest: "v2.0.0", URL: "https://github.com/r", Available: true}, f.err
}
func (f *fakeUpdater) Start(version string) error {
	if f.err == nil {
		f.started = version
	}
	return f.err
}
func (f *fakeUpdater) Progress() (update.Progress, bool, error) {
	if f.progress == nil {
		return update.Progress{}, false, nil
	}
	return *f.progress, true, nil
}

type fakeRuntimes struct {
	calls    []string
	err      error
	progress *job.Progress
}

func (f *fakeRuntimes) List(context.Context) ([]runtimes.Overview, error) {
	return []runtimes.Overview{{Runtime: runtimes.Runtime{ID: "go", Name: "Go", Source: "go.dev"},
		Installed: []runtimes.Installed{{Line: "1.26", Version: "1.26.11", Previous: "1.26.10", Update: "1.26.12", Default: true, Support: runtimes.StatusEnded}},
		Available: []runtimes.Line{{Name: "1.27", Version: "1.27.5"}}}}, nil
}
func (f *fakeRuntimes) call(name, runtime, line string) error {
	f.calls = append(f.calls, name+" "+runtime+" "+line)
	return f.err
}
func (f *fakeRuntimes) Check(context.Context) error { return f.call("check", "", "") }
func (f *fakeRuntimes) Install(_ context.Context, runtime, line string) error {
	return f.call("install", runtime, line)
}
func (f *fakeRuntimes) RollBack(_ context.Context, runtime, line string) error {
	return f.call("rollback", runtime, line)
}
func (f *fakeRuntimes) SetDefault(_ context.Context, runtime, line string) error {
	return f.call("default", runtime, line)
}
func (f *fakeRuntimes) ClearDefault(_ context.Context, runtime, line string) error {
	return f.call("clear", runtime, line)
}
func (f *fakeRuntimes) Remove(_ context.Context, runtime, line string) error {
	return f.call("remove", runtime, line)
}
func (f *fakeRuntimes) Progress() (job.Progress, bool) {
	if f.progress == nil {
		return job.Progress{}, false
	}
	return *f.progress, true
}

type browser struct {
	databases    *fakeDatabases
	tokens       *apitokens.Service
	applications *fakeApplications
	runtimes     *fakeRuntimes
	updater      *fakeUpdater
	t            *testing.T
	handler      http.Handler
	host         string
	cookies      map[string]*http.Cookie
}

func newBrowser(t *testing.T, service *fakeProxy) *browser {
	t.Helper()
	database, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	accounts, err := users.New(database)
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.Create(t.Context(), "admin@example.com", "correct password"); err != nil {
		t.Fatal(err)
	}
	authentication, err := auth.New(auth.Config{SessionSecret: strings.Repeat("s", 32)}, database)
	if err != nil {
		t.Fatal(err)
	}
	updater, installed, applications, engines := &fakeUpdater{}, &fakeRuntimes{}, &fakeApplications{}, &fakeDatabases{}
	// The applications are fake, but a token needs a real one.
	if _, err := database.CreateApplication(t.Context(), store.Application{Name: "shop", Type: "service", Port: 20000}); err != nil {
		t.Fatal(err)
	}
	tokens, err := apitokens.New(database, store.TokenApplications{Store: database})
	if err != nil {
		t.Fatal(err)
	}
	connections, err := NewConnections(database)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(Config{Connections: connections, Authentication: authentication, Proxy: service, Metrics: fakeMetrics{}, Users: accounts, Updater: updater, Runtimes: installed, Applications: applications, Tokens: tokens, Databases: engines, PanelAddress: "127.0.0.1:8080", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	routes, err := handler.Routes()
	if err != nil {
		t.Fatal(err)
	}
	return &browser{databases: engines, tokens: tokens, applications: applications, updater: updater, runtimes: installed, t: t, handler: routes, host: "localhost:8080", cookies: map[string]*http.Cookie{}}
}

func (b *browser) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	b.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	request.Host = b.host
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, cookie := range b.cookies {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	b.handler.ServeHTTP(response, request)
	for _, cookie := range response.Result().Cookies() {
		b.cookies[cookie.Name] = cookie
	}
	return response
}

var tokenPattern = regexp.MustCompile(`name="csrf_token" value="([0-9a-f]{64})"`)

func (b *browser) token(path string) string {
	b.t.Helper()
	match := tokenPattern.FindStringSubmatch(b.do(http.MethodGet, path, nil).Body.String())
	if match == nil {
		b.t.Fatalf("%s has no form token", path)
	}
	return match[1]
}

func (b *browser) signIn() {
	b.t.Helper()
	response := b.do(http.MethodPost, "/login", url.Values{"csrf_token": {b.token("/login")}, "email": {"admin@example.com"}, "password": {"correct password"}})
	if response.Code != http.StatusSeeOther {
		b.t.Fatalf("sign-in status = %d: %s", response.Code, response.Body)
	}
}

func TestNewRequiresAuthentication(t *testing.T) {
	if _, err := New(Config{Proxy: &fakeProxy{}, Metrics: fakeMetrics{}, Logger: slog.Default()}); err == nil {
		t.Fatal("the panel started without authentication")
	}
}

func TestEveryPageRequiresSignIn(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	for _, path := range []string{"/", "/setup", "/setup/status", "/dashboard", "/dashboard/metrics", "/settings", "/settings/update", "/settings/update/check", "/settings/update/status", "/runtimes", "/runtimes/progress", "/runtimes/progress/status", "/applications", "/applications/new", "/applications/shop", "/applications/shop/logs", "/applications/shop/proxy", "/settings/proxy", "/databases", "/databases/shop", "/databases/shop/sql", "/database-engines/postgres", "/database-backups/postgres/shop/backup-1.sql", "/database-progress", "/unknown"} {
		response := b.do(http.MethodGet, path, nil)
		if response.Code != http.StatusSeeOther || !strings.HasPrefix(response.Header().Get("Location"), "/login") {
			t.Errorf("%s: status %d, location %q", path, response.Code, response.Header().Get("Location"))
		}
	}
	for _, path := range []string{"/healthz", "/static/app.css", "/static/setup.js", "/static/redlaunch-mark.svg"} {
		if response := b.do(http.MethodGet, path, nil); response.Code != http.StatusOK {
			t.Errorf("%s: status %d", path, response.Code)
		}
	}
}

func TestSignInRejectsWrongPassword(t *testing.T) {
	b := newBrowser(t, &fakeProxy{})
	response := b.do(http.MethodPost, "/login", url.Values{"csrf_token": {b.token("/login")}, "email": {"admin@example.com"}, "password": {"wrong password"}})
	if response.Code != http.StatusUnauthorized || b.cookies["redlaunch_native_session"] != nil {
		t.Fatalf("status = %d", response.Code)
	}
}

func TestFirstRunSetup(t *testing.T) {
	service := &fakeProxy{}
	b := newBrowser(t, service)
	b.signIn()
	if response := b.do(http.MethodGet, "/dashboard", nil); response.Header().Get("Location") != "/setup" {
		t.Fatalf("dashboard before setup: %d %q", response.Code, response.Header().Get("Location"))
	}
	token := b.token("/setup")
	if response := b.do(http.MethodPost, "/setup", url.Values{"csrf_token": {strings.Repeat("0", 64)}}); response.Code != http.StatusForbidden || service.progress != nil {
		t.Fatalf("forged setup status = %d", response.Code)
	}
	response := b.do(http.MethodPost, "/setup", url.Values{"csrf_token": {token}, "domain": {"panel.example.com"}})
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `data-status-url="/setup/status"`) {
		t.Fatalf("setup status = %d: %s", response.Code, response.Body)
	}
	service.progress = &job.Progress{State: "failed", Err: errors.New("<b>apt</b>")}
	if body := b.do(http.MethodGet, "/setup/status", nil).Body.String(); !strings.Contains(body, "&lt;b&gt;apt") {
		t.Fatalf("failure is missing or not escaped: %s", body)
	}
	if body := b.do(http.MethodGet, "/setup", nil).Body.String(); strings.Contains(body, "data-setup-progress") {
		t.Fatal("setup cannot be repeated after a failure")
	}
	service.installed = true
	if response := b.do(http.MethodGet, "/setup", nil); response.Header().Get("Location") != "/dashboard" {
		t.Fatalf("setup after installation: %d", response.Code)
	}
}

func TestDashboardEscapesProcessNames(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	body := b.do(http.MethodGet, "/dashboard", nil).Body.String()
	if !strings.Contains(body, "12.5%") || !strings.Contains(body, "&lt;script&gt;") || strings.Contains(body, "<code title=\"<script>") {
		t.Fatalf("dashboard: %s", body)
	}
}

func TestSettingsDomain(t *testing.T) {
	service := &fakeProxy{installed: true}
	b := newBrowser(t, service)
	b.signIn()
	form := url.Values{"csrf_token": {b.token("/settings")}, "domain": {"panel.example.com"}}
	if response := b.do(http.MethodPost, "/settings/domain", form); response.Code != http.StatusSeeOther || service.domain != "panel.example.com" {
		t.Fatalf("status = %d, domain = %q", response.Code, service.domain)
	}
	service.err = proxy.ErrDomainInvalid
	if response := b.do(http.MethodPost, "/settings/domain", form); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid domain status = %d", response.Code)
	}
	service.err = errors.New("internal path /etc/caddy")
	if response := b.do(http.MethodPost, "/settings/domain", form); response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "/etc/caddy") {
		t.Fatalf("failed change: %d %s", response.Code, response.Body)
	}
}

func TestCookiesAreSecureOnlyOnThePublicHostname(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true, domain: "panel.example.com"})
	b.signIn()
	if b.cookies["redlaunch_native_session"].Secure {
		t.Fatal("the tunnel cookie would be unusable over HTTP")
	}
	b.host, b.cookies = "panel.example.com", map[string]*http.Cookie{}
	b.signIn()
	if !b.cookies["redlaunch_native_session"].Secure || !b.cookies["redlaunch_native_csrf"].Secure {
		t.Fatal("public cookies are not marked Secure")
	}
}

func TestUserManagement(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/settings")
	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		form.Set("csrf_token", token)
		return b.do(http.MethodPost, path, form)
	}
	if response := b.do(http.MethodPost, "/settings/users", url.Values{"email": {"x@example.com"}}); response.Code != http.StatusForbidden {
		t.Fatalf("forged request status = %d", response.Code)
	}
	if response := post("/settings/users/delete", url.Values{"id": {"1"}}); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "last user cannot be deleted.") {
		t.Fatalf("last user: %d", response.Code)
	}
	for want, form := range map[string]url.Values{
		"The passwords do not match.":       {"email": {"b@example.com"}, "password": {"long password"}, "password_confirmation": {"different"}},
		"Use a password of 8–128":           {"email": {"b@example.com"}, "password": {"short"}, "password_confirmation": {"short"}},
		"Enter a valid email address.":      {"email": {"nobody"}, "password": {"long password"}, "password_confirmation": {"long password"}},
		"this email address already exists": {"email": {"admin@example.com"}, "password": {"long password"}, "password_confirmation": {"long password"}},
	} {
		response := post("/settings/users", form)
		if body := response.Body.String(); response.Code != http.StatusBadRequest || !strings.Contains(body, want) || strings.Contains(body, "long password") {
			t.Errorf("%s: status %d", want, response.Code)
		}
	}
	if response := post("/settings/users", url.Values{"email": {"b@example.com"}, "password": {"long password"}, "password_confirmation": {"long password"}}); response.Code != http.StatusSeeOther {
		t.Fatalf("create status = %d", response.Code)
	}
	if body := b.do(http.MethodGet, "/settings?user_action=delete&user_id=2", nil).Body.String(); !strings.Contains(body, "Remove <span data-user-display>b@example.com</span>") {
		t.Fatal("the delete dialog does not name the user")
	}
	if response := post("/settings/users/delete", url.Values{"id": {"2"}}); response.Code != http.StatusSeeOther {
		t.Fatalf("delete status = %d", response.Code)
	}
	if response := post("/settings/users/password", url.Values{"id": {"1"}, "password": {"another password"}, "password_confirmation": {"another password"}}); response.Code != http.StatusSeeOther {
		t.Fatalf("password status = %d", response.Code)
	}
	if response := b.do(http.MethodGet, "/settings", nil); !strings.HasPrefix(response.Header().Get("Location"), "/login") {
		t.Fatal("the session survived a password change")
	}
}

func TestUpdate(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/settings/update/check")
	if response := b.do(http.MethodPost, "/settings/update", url.Values{"version": {"v2.0.0"}}); response.Code != http.StatusForbidden || b.updater.started != "" {
		t.Fatalf("forged request status = %d", response.Code)
	}
	if response := b.do(http.MethodPost, "/settings/update", url.Values{"csrf_token": {token}, "version": {"v2.0.0"}}); response.Header().Get("Location") != "/settings/update" || b.updater.started != "v2.0.0" {
		t.Fatalf("update status = %d", response.Code)
	}
	for want, job := range map[string]update.Progress{
		`data-state="running"`:                       {State: "running", To: "v2.0.0"},
		"Updated to v2.0.0":                          {State: "complete", Downloaded: true, To: "v2.0.0"},
		"Nothing was changed":                        {State: "failed", From: "v1.0.0", To: "v2.0.0"},
		"v2.0.0 did not start, so v1.0.0":            {State: "rolled_back", Downloaded: true, From: "v1.0.0", To: "v2.0.0"},
		"restoring v1.0.0 also failed":               {State: "failed", Downloaded: true, From: "v1.0.0", To: "v2.0.0"},
		"The panel is restarting. This page reconne": {State: "running", Downloaded: true, To: "v2.0.0"},
	} {
		b.updater.progress = &job
		for _, path := range []string{"/settings/update", "/settings/update/status"} {
			if body := b.do(http.MethodGet, path, nil).Body.String(); !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
	}
	b.updater.err = errors.New("secret detail")
	if body := b.do(http.MethodGet, "/settings/update/check", nil).Body.String(); !strings.Contains(body, "Release information is unavailable") || strings.Contains(body, "secret detail") {
		t.Fatalf("failed check: %s", body)
	}
}

func TestRuntimes(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	body := b.do(http.MethodGet, "/runtimes", nil).Body.String()
	for _, want := range []string{"1.26.11", "No longer updated", "Update available: 1.26.12", "Previous build: 1.26.10", `<option value="1.27">`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "<dialog") {
		t.Error("the removal dialog is open without a request")
	}
	if body := b.do(http.MethodGet, "/runtimes?remove=go&line=1.26", nil).Body.String(); !strings.Contains(body, "Remove Go 1.26</h2>") {
		t.Error("the removal is not confirmed")
	}
	token := b.token("/runtimes")
	paths := map[string]string{"/runtimes/install": "install", "/runtimes/rollback": "rollback", "/runtimes/default": "default", "/runtimes/default/clear": "clear", "/runtimes/remove": "remove"}
	for path, name := range paths {
		b.runtimes.calls = nil
		form := url.Values{"runtime": {"go"}, "line": {"1.26"}}
		if response := b.do(http.MethodPost, path, form); response.Code != http.StatusForbidden || len(b.runtimes.calls) != 0 {
			t.Errorf("%s accepted a forged request", path)
		}
		form.Set("csrf_token", token)
		if response := b.do(http.MethodPost, path, form); response.Code != http.StatusSeeOther || strings.Join(b.runtimes.calls, ",") != name+" go 1.26" {
			t.Errorf("%s: status %d, calls %q", path, response.Code, b.runtimes.calls)
		}
	}
	for err, status := range map[error]int{job.ErrRunning: 409, runtimes.ErrUnknown: 400, &runtimes.CommandExistsError{Path: "/usr/local/bin/go"}: 400, errors.New("hidden detail"): 500} {
		b.runtimes.err = err
		response := b.do(http.MethodPost, "/runtimes/default", url.Values{"csrf_token": {token}, "runtime": {"go"}, "line": {"1.26"}})
		if response.Code != status || strings.Contains(response.Body.String(), "hidden detail") {
			t.Errorf("%v: status %d", err, response.Code)
		}
	}
	b.runtimes.progress = &job.Progress{Title: "Updating Go to 1.26.12", State: "failed", Err: errors.New("no space left"), Stages: []job.Stage{{Label: "Unpack", State: "failed"}}}
	for _, path := range []string{"/runtimes/progress", "/runtimes/progress/status"} {
		if body := b.do(http.MethodGet, path, nil).Body.String(); !strings.Contains(body, "Updating Go to 1.26.12") || !strings.Contains(body, "no space left") {
			t.Errorf("%s lacks the failure", path)
		}
	}
}
