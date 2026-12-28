package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"redlaunch/internal/application"
	"redlaunch/internal/native/databases"
	"redlaunch/internal/native/job"
)

type fakeDatabases struct {
	calls    []string
	err      error
	empty    bool
	progress *job.Progress
	backup   string
	schemas  error
}

func (f *fakeDatabases) call(format string, args ...any) error {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
	return f.err
}

func (f *fakeDatabases) List(context.Context) ([]databases.Overview, error) {
	postgres, mysql := databases.Overview{Engine: databases.Engines[0]}, databases.Overview{Engine: databases.Engines[2], Unavailable: "MySQL packages exist only for x86-64 servers."}
	if !f.empty {
		postgres.State, postgres.Major, postgres.Version, postgres.Update, postgres.Running, postgres.Databases = "installed", "18", "18.1", "18.2", true, 1
	}
	return []databases.Overview{postgres, mysql}, nil
}
func (f *fakeDatabases) Install(_ context.Context, provider, major string) error {
	return f.call("install %s %s", provider, major)
}
func (f *fakeDatabases) Update(_ context.Context, provider string) error {
	return f.call("update %s", provider)
}
func (f *fakeDatabases) Remove(_ context.Context, provider string) error {
	return f.call("remove %s", provider)
}
func (f *fakeDatabases) Control(_ context.Context, provider, action string) error {
	return f.call("%s %s", action, provider)
}
func (f *fakeDatabases) Check(context.Context) error { return f.call("check") }
func (f *fakeDatabases) Logs(context.Context, string) (string, error) {
	return "ready\n<script>alert(1)</script>\n", nil
}
func (f *fakeDatabases) Progress() (job.Progress, bool) {
	if f.progress == nil {
		return job.Progress{}, false
	}
	return *f.progress, true
}
func (f *fakeDatabases) Databases(context.Context) ([]application.ManagedDatabase, error) {
	if f.empty {
		return nil, nil
	}
	return []application.ManagedDatabase{{ID: 1, Name: "shop", Owner: "shop_owner", Provider: "postgres"}, {ID: 2, Name: "blog", Owner: "blogger", Provider: "postgres"}}, nil
}
func (f *fakeDatabases) Database(ctx context.Context, name string) (application.ManagedDatabase, error) {
	all, _ := f.Databases(ctx)
	for _, database := range all {
		if database.Name == name {
			return database, nil
		}
	}
	return application.ManagedDatabase{}, application.ErrManagedDatabaseNotFound
}
func (f *fakeDatabases) Create(_ context.Context, provider, name, owner string) (*databases.Credentials, error) {
	if err := f.call("create %s %s %s", provider, name, owner); err != nil || owner == "blogger" {
		return nil, err
	}
	return &databases.Credentials{Username: owner, Password: "GENERATED", URI: "postgresql://" + owner + ":GENERATED@127.0.0.1/" + name}, nil
}
func (f *fakeDatabases) Delete(_ context.Context, name string) error {
	return f.call("delete %s", name)
}
func (f *fakeDatabases) Connections(context.Context, string) ([]application.ManagedDatabaseConnection, error) {
	return []application.ManagedDatabaseConnection{{Username: "shop_owner", URI: "postgresql://shop_owner:PASSWORD@127.0.0.1:5432/shop"}}, nil
}
func (f *fakeDatabases) Users(context.Context) ([]application.ManagedDatabaseUserDetail, error) {
	return []application.ManagedDatabaseUserDetail{{User: application.ManagedDatabaseUser{Username: "shop_owner", Provider: "postgres"}, Databases: []string{"blog"}}, {User: application.ManagedDatabaseUser{Username: "reader", Provider: "postgres"}}}, nil
}
func (f *fakeDatabases) CreateUser(_ context.Context, provider, username string, names []string) (databases.Credentials, error) {
	return databases.Credentials{Username: username, Password: "GENERATED"}, f.call("create-user %s %s %v", provider, username, names)
}
func (f *fakeDatabases) ResetPassword(_ context.Context, username string) (databases.Credentials, error) {
	return databases.Credentials{Username: username, Password: "GENERATED"}, f.call("password %s", username)
}
func (f *fakeDatabases) SetAccess(_ context.Context, username string, names []string) error {
	return f.call("access %s %v", username, names)
}
func (f *fakeDatabases) DeleteUser(_ context.Context, username string) error {
	return f.call("delete-user %s", username)
}
func (f *fakeDatabases) Backups(string, string) ([]databases.Backup, error) {
	return []databases.Backup{{FileName: "backup-1.sql", SizeBytes: 2048}}, nil
}
func (f *fakeDatabases) Kept(context.Context) ([]databases.KeptBackups, error) {
	return []databases.KeptBackups{{Engine: databases.Engines[1], Database: "old", Backups: []databases.Backup{{FileName: "backup-9.sql"}}}}, nil
}
func (f *fakeDatabases) OpenBackup(provider, database, fileName string) (*os.File, error) {
	if err := f.call("open %s %s %s", provider, database, fileName); err != nil {
		return nil, err
	}
	return os.Open(f.backup)
}
func (f *fakeDatabases) DeleteBackup(_ context.Context, provider, database, fileName string) error {
	return f.call("delete-backup %s %s %s", provider, database, fileName)
}
func (f *fakeDatabases) StartBackup(_ context.Context, name string) error {
	return f.call("backup %s", name)
}
func (f *fakeDatabases) StartRestore(_ context.Context, name, fileName string) error {
	return f.call("restore %s %s", name, fileName)
}
func (f *fakeDatabases) Schedules(context.Context) (map[int64]application.BackupSchedule, error) {
	return map[int64]application.BackupSchedule{1: {ServiceID: 1, Enabled: true, ScheduleType: "daily", Hour: 4, RetentionDays: 9, LastBackupStatus: "failed"}}, nil
}
func (f *fakeDatabases) SaveSchedule(_ context.Context, name string, input application.BackupScheduleInput) error {
	return f.call("schedule %s %+v", name, input)
}
func (f *fakeDatabases) Schemas(context.Context, string) ([]application.DatabaseSchema, error) {
	return []application.DatabaseSchema{{Name: "public", Tables: []application.DatabaseTable{{Name: "orders", SQL: `SELECT * FROM "public"."orders" LIMIT 1000;`}}}}, f.schemas
}
func (f *fakeDatabases) Query(_ context.Context, name, sql string) (application.DatabaseQueryResult, error) {
	return application.DatabaseQueryResult{Columns: []string{"value"}, Rows: [][]string{{"<b>bold</b>"}}}, f.call("query %s %s", name, sql)
}
func (f *fakeDatabases) Import(_ context.Context, name string, dump io.Reader) error {
	contents, _ := io.ReadAll(dump)
	return f.call("import %s %s", name, contents)
}

func TestDatabasePages(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	for path, wants := range map[string][]string{
		"/databases":                                         {`href="/databases/shop"`, "Last backup failed", "Not scheduled", "Backups of deleted databases", "/database-backups/mariadb/old/backup-9.sql", "Update available: <code>18.2</code>", "only for x86-64", "Delete its databases first", "This user owns a database"},
		"/databases?action=create":                           {"Create database</h2>", `<option value="postgres"`},
		"/databases?action=access&name=shop_owner":           {"Change access</h2>", `value="blog" checked`},
		"/databases?action=delete-user&name=reader":          {"Delete database user</h2>", `action="/database-users/delete"`, `name="name" value="reader"`},
		"/databases?action=password&name=reader":             {"The current password of reader stops working"},
		"/databases?action=update&engine=postgres":           {"Update PostgreSQL</h2>", "every open connection ends"},
		"/databases?action=remove&engine=mariadb":            {`action="/database-engines/mariadb/remove"`},
		"/databases/shop":                                    {"postgresql://shop_owner:PASSWORD@127.0.0.1:5432/shop", "ssh -N -L 15432:127.0.0.1:5432", "If you lose the server, you lose every backup that you did not download", "2.0 KB", `name="retention_days" type="number" min="1" max="3650" value="9"`},
		"/databases/shop?action=delete":                      {"Delete database</h2>", `action="/databases/shop/delete"`},
		"/databases/shop?action=restore&file=backup-1.sql":   {"Restore backup</h2>", `name="file" value="backup-1.sql"`},
		"/databases/shop/sql":                                {"SQL workspace</h1>", "orders", `action="/databases/shop/sql/query"`, "database-workspace.js"},
		"/database-engines/postgres":                         {"PostgreSQL</h1>", "&lt;script&gt;alert(1)"},
		"/databases?action=delete-user&name=%22%3E%3Cscript": {"&#34;&gt;&lt;script"},
	} {
		response := b.do(http.MethodGet, path, nil)
		if response.Code != http.StatusOK {
			t.Errorf("%s: status %d", path, response.Code)
		}
		for _, want := range wants {
			if !strings.Contains(response.Body.String(), want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
	}
	// The owner already has access, so there is nothing to choose.
	if body := b.do(http.MethodGet, "/databases?action=access&name=shop_owner", nil).Body.String(); strings.Contains(body, `name="databases" value="shop"`) {
		t.Error("the owned database can be deselected")
	}
	for path, status := range map[string]int{"/databases/missing": 404, "/databases/missing/sql": 404, "/database-progress/status": 404, "/database-progress": 303, "/database-engines/mysql": 303} {
		if response := b.do(http.MethodGet, path, nil); response.Code != status {
			t.Errorf("%s: status %d", path, response.Code)
		}
	}
	b.databases.empty = true
	body := b.do(http.MethodGet, "/databases?action=create", nil).Body.String()
	if !strings.Contains(body, `data-application-initial-tab="engines"`) || strings.Contains(body, "<dialog") {
		t.Error("a server without engines does not start with them")
	}
}

func TestDatabaseChanges(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/databases")
	for _, test := range []struct {
		path string
		form url.Values
		call string
		next string
	}{
		{"/databases", url.Values{"engine": {"postgres"}, "name": {" news "}, "owner": {"blogger"}}, "create postgres news blogger", "/databases/news?done=created"},
		{"/databases/shop/delete", url.Values{}, "delete shop", "/databases?done=deleted"},
		{"/databases/shop/backups", url.Values{}, "backup shop", "/database-progress?database=shop"},
		{"/databases/shop/backups/restore", url.Values{"file": {"backup-1.sql"}}, "restore shop backup-1.sql", "/database-progress?database=shop"},
		{"/databases/shop/backups/schedule", url.Values{"enabled": {"on"}, "schedule_type": {"weekly"}, "hour": {"3"}, "minute": {"x"}, "weekday": {"friday"}, "retention_days": {"7"}},
			"schedule shop {Enabled:true ScheduleType:weekly Hour:3 Minute:-1 Weekday:friday RetentionDays:7}", "/databases/shop?tab=backups&done=schedule"},
		{"/database-backups/postgres/shop/delete", url.Values{"file": {"backup-1.sql"}}, "delete-backup postgres shop backup-1.sql", "/databases/shop?tab=backups&done=backup"},
		{"/database-backups/mariadb/shop/delete", url.Values{"file": {"backup-1.sql"}}, "delete-backup mariadb shop backup-1.sql", "/databases?done=backup"},
		{"/database-users/access", url.Values{"name": {"reader"}, "databases": {"shop", "blog"}}, "access reader [shop blog]", "/databases?tab=users&done=access"},
		{"/database-users/delete", url.Values{"name": {"reader"}}, "delete-user reader", "/databases?tab=users&done=user"},
		{"/database-engines/check", url.Values{}, "check", "/databases?tab=engines&done=checked"},
		{"/database-engines/mariadb/install", url.Values{"version": {"11.8"}}, "install mariadb 11.8", "/database-progress"},
		{"/database-engines/postgres/update", url.Values{}, "update postgres", "/database-progress"},
		{"/database-engines/postgres/remove", url.Values{}, "remove postgres", "/database-progress"},
		{"/database-engines/postgres/stop", url.Values{}, "stop postgres", "/databases?tab=engines&done=stop"},
	} {
		b.databases.calls = nil
		if response := b.do(http.MethodPost, test.path, test.form); response.Code != http.StatusForbidden || len(b.databases.calls) != 0 {
			t.Errorf("%s accepted a forged request", test.path)
		}
		test.form.Set("csrf_token", token)
		response := b.do(http.MethodPost, test.path, test.form)
		if response.Code != http.StatusSeeOther || response.Header().Get("Location") != test.next || strings.Join(b.databases.calls, ",") != test.call {
			t.Errorf("%s: status %d, location %q, calls %q", test.path, response.Code, response.Header().Get("Location"), b.databases.calls)
		}
	}
	b.databases.calls = nil
	if response := b.do(http.MethodPost, "/database-engines/postgres/mask", url.Values{"csrf_token": {token}}); response.Code != http.StatusNotFound || len(b.databases.calls) != 0 {
		t.Errorf("unknown action: status %d", response.Code)
	}
}

func TestDatabasePasswordsAreShownOnce(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/databases")
	for path, form := range map[string]url.Values{
		"/databases":               {"engine": {"postgres"}, "name": {"shop"}, "owner": {"new_owner"}},
		"/database-users":          {"engine": {"postgres"}, "name": {"new_user"}, "databases": {"shop"}},
		"/database-users/password": {"name": {"reader"}},
	} {
		form.Set("csrf_token", token)
		response := b.do(http.MethodPost, path, form)
		if !strings.Contains(response.Body.String(), `value="GENERATED"`) || response.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s does not show the password: status %d", path, response.Code)
		}
	}
	for _, path := range []string{"/databases", "/databases/shop"} {
		if strings.Contains(b.do(http.MethodGet, path, nil).Body.String(), "GENERATED") {
			t.Errorf("%s shows a password again", path)
		}
	}
}

func TestDatabaseErrors(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/databases")
	for err, want := range map[error]struct {
		status  int
		message string
	}{
		job.ErrRunning:                              {409, "A backup, restore, or package change is running"},
		databases.ErrNotRunning:                     {409, "Start it first"},
		databases.ErrNameReserved:                   {400, "This name is reserved"},
		application.ErrManagedDatabaseAlreadyExists: {409, "already exists"},
		errors.New(`ERROR: database "shop" is being accessed by other users`): {409, "Programs are still connected"},
		errors.New("hidden detail"): {500, "Check the panel log"},
	} {
		b.databases.err = err
		for _, path := range []string{"/databases", "/database-users", "/databases/shop/delete", "/databases/shop/backups", "/database-users/delete", "/database-engines/postgres/remove"} {
			response := b.do(http.MethodPost, path, url.Values{"csrf_token": {token}, "engine": {"postgres"}, "name": {"typed"}})
			body := response.Body.String()
			if response.Code != want.status || !strings.Contains(body, want.message) || strings.Contains(body, "hidden detail") {
				t.Errorf("%s with %q: status %d", path, err, response.Code)
			}
			if path == "/databases" && !strings.Contains(body, `value="typed"`) {
				t.Error("the form lost its values")
			}
		}
	}
}

func TestDatabaseProgress(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	b.databases.progress = &job.Progress{Title: "Backing up shop", State: "failed", Err: errors.New("no space left"), Stages: []job.Stage{{Label: "Write the backup", State: "failed"}}}
	for path, next := range map[string]string{"/database-progress": "/databases?tab=engines", "/database-progress/status?database=shop": "/databases/shop?tab=backups", "/database-progress?database=shop": "/databases/shop?tab=backups"} {
		if body := b.do(http.MethodGet, path, nil).Body.String(); !strings.Contains(body, "Backing up shop") || !strings.Contains(body, "no space left") || !strings.Contains(body, next) {
			t.Errorf("%s lacks the failure or its way back", path)
		}
	}
}

func TestDownloadBackup(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.databases.backup = filepath.Join(t.TempDir(), "backup")
	if err := os.WriteFile(b.databases.backup, []byte("-- dump"), 0o600); err != nil {
		t.Fatal(err)
	}
	const path = "/database-backups/postgres/shop/backup-1.sql"
	if response := b.do(http.MethodGet, path, nil); response.Code != http.StatusSeeOther || len(b.databases.calls) != 0 {
		t.Fatalf("a visitor got status %d", response.Code)
	}
	b.signIn()
	response := b.do(http.MethodGet, path, nil)
	if response.Body.String() != "-- dump" || response.Header().Get("Content-Disposition") != `attachment; filename="shop-backup-1.sql"` || response.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("status %d, headers %v", response.Code, response.Header())
	}
	b.databases.err = application.ErrBackupFileNameInvalid
	if response := b.do(http.MethodGet, "/database-backups/postgres/shop/..%2F..%2Fpanel.db", nil); response.Code != http.StatusNotFound {
		t.Errorf("status %d", response.Code)
	}
}

func TestSQLWorkspace(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/databases/shop/sql")
	const path = "/databases/shop/sql/query"
	if response := b.do(http.MethodPost, path, url.Values{"sql": {"SELECT 1"}}); response.Code != http.StatusForbidden || len(b.databases.calls) != 0 {
		t.Error("a forged query was accepted")
	}
	body := b.do(http.MethodPost, path, url.Values{"csrf_token": {token}, "sql": {"SELECT 1"}}).Body.String()
	if !strings.Contains(body, "&lt;b&gt;bold") || !strings.Contains(body, "SELECT 1</textarea>") {
		t.Error("the page lacks the escaped result or the statement")
	}
	b.do(http.MethodPost, path, url.Values{"csrf_token": {token}, "action": {"show-data"}, "schema": {"public"}, "table": {"orders"}})
	if calls := strings.Join(b.databases.calls, ","); calls != `query shop SELECT 1,query shop SELECT * FROM "public"."orders" LIMIT 1000;` {
		t.Errorf("calls %q", calls)
	}
	b.databases.schemas = errors.New("hidden detail")
	if body := b.do(http.MethodGet, "/databases/shop/sql", nil).Body.String(); !strings.Contains(body, "The tables could not be read") || strings.Contains(body, "hidden detail") {
		t.Error("the page does not explain missing tables")
	}
}

func TestImportDump(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	upload := func(token, confirm string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		_ = form.WriteField("csrf_token", token)
		_ = form.WriteField("confirm", confirm)
		file, _ := form.CreateFormFile("dump", "dump.sql")
		_, _ = file.Write([]byte("SELECT 1;"))
		_ = form.Close()
		request := httptest.NewRequest(http.MethodPost, "/databases/shop/sql/import", &body)
		request.Host = b.host
		request.Header.Set("Content-Type", form.FormDataContentType())
		for _, cookie := range b.cookies {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		b.handler.ServeHTTP(response, request)
		return response
	}
	token := b.token("/databases/shop/sql")
	if response := upload("forged", "1"); response.Code != http.StatusForbidden || len(b.databases.calls) != 0 {
		t.Errorf("a forged import got status %d", response.Code)
	}
	if response := upload(token, ""); response.Code != http.StatusUnprocessableEntity || len(b.databases.calls) != 0 {
		t.Errorf("an unconfirmed import got status %d", response.Code)
	}
	if response := upload(token, "1"); response.Code != http.StatusSeeOther || strings.Join(b.databases.calls, ",") != "import shop SELECT 1;" {
		t.Errorf("status %d, calls %q", response.Code, b.databases.calls)
	}
	b.databases.err = databases.ErrImportFailed
	if response := upload(token, "1"); response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "The import failed.") {
		t.Errorf("a failed import got status %d", response.Code)
	}
}
