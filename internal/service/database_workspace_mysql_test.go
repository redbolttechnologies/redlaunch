package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"redlaunch/internal/application"
	"redlaunch/internal/compose"
)

type mysqlWorkspaceRunnerFake struct {
	*managedDatabasesRunnerFake
	queries     []string
	logins      []string
	passwords   []string
	databases   []string
	tables      []bool
	output      string
	queryErr    error
	imported    []byte
	importErr   error
	queryFlavor compose.MySQLFlavor
}

func (r *mysqlWorkspaceRunnerFake) QueryMySQLDatabase(_ context.Context, _, _ string, flavor compose.MySQLFlavor, database, login, password, sql string, table bool) (string, error) {
	r.queries = append(r.queries, sql)
	r.queryFlavor = flavor
	r.databases, r.logins, r.passwords, r.tables = append(r.databases, database), append(r.logins, login), append(r.passwords, password), append(r.tables, table)
	return r.output, r.queryErr
}

func (r *mysqlWorkspaceRunnerFake) ImportMySQLDatabase(_ context.Context, _, _ string, _ compose.MySQLFlavor, database, login, password string, contents []byte) error {
	r.databases, r.logins, r.passwords, r.imported = append(r.databases, database), append(r.logins, login), append(r.passwords, password), contents
	return r.importErr
}

func newMySQLWorkspaceService(t *testing.T) (*ManagedDatabases, *mysqlWorkspaceRunnerFake) {
	t.Helper()
	base := &managedDatabasesRunnerFake{running: true}
	managed := enabledManagedDatabasesForCreation(t, base)
	createMariaDB(t, managed, "shop_db", "shop")
	runner := &mysqlWorkspaceRunnerFake{managedDatabasesRunnerFake: base}
	managed.runner = runner
	base.mysqlCalls = nil
	return managed, runner
}

func TestMySQLWorkspaceListsTablesAndColumns(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	runner.mysqlFunc = func(string) (string, error) {
		return "empty\t\norders\tid\norders\tz_column\norders\ta_column\nodd`; DROP TABLE orders;--\tquoted`column\ntab\\tname\tx\n", nil
	}
	item, schemas, err := managed.GetDatabaseWorkspace(t.Context(), "shop_db")
	if err != nil {
		t.Fatal(err)
	}
	if item.Provider != application.ManagedDatabaseProviderMariaDB || len(schemas) != 1 || schemas[0].Name != "shop_db" {
		t.Fatalf("workspace = %#v %#v", item, schemas)
	}
	tables := schemas[0].Tables
	if len(tables) != 4 || len(tables[0].Columns) != 0 {
		t.Fatalf("tables = %#v", tables)
	}
	if got := strings.Join(tables[1].Columns, ","); got != "id,z_column,a_column" {
		t.Fatalf("columns not in ordinal order: %s", got)
	}
	if got := tables[2].SQL; got != "SELECT * FROM `shop_db`.`odd``; DROP TABLE orders;--` LIMIT 1000;" {
		t.Fatalf("unquoted identifier: %s", got)
	}
	if tables[3].Name != "tab\tname" {
		t.Fatalf("escapes were not reversed: %q", tables[3].Name)
	}
	query := runner.mysqlCalls[len(runner.mysqlCalls)-1]
	if !strings.Contains(query, "table_schema = 'shop_db'") || !strings.Contains(query, "ORDER BY t.table_name, c.ordinal_position") {
		t.Fatalf("metadata query = %s", query)
	}
	if len(runner.queries) != 0 {
		t.Fatal("listing tables ran workspace SQL")
	}
}

func TestMySQLWorkspaceRejectsMalformedMetadata(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	runner.mysqlFunc = func(string) (string, error) { return "orders\n", nil }
	if _, _, err := managed.GetDatabaseWorkspace(t.Context(), "shop_db"); err == nil {
		t.Fatal("accepted malformed metadata")
	}
	runner.mysqlFunc = func(string) (string, error) { return "", errors.New("Access denied for password hunter2") }
	if _, _, err := managed.GetDatabaseWorkspace(t.Context(), "shop_db"); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("diagnostic leaked: %v", err)
	}
}

func TestMySQLWorkspaceQueryUsesTemporaryScopedLogin(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	runner.output = "id\tvalue\n1\ta\\tb\n2\tNULL\n3\tx\\ny\n"
	result, err := managed.RunDatabaseQuery(t.Context(), "shop_db", "SELECT * FROM example;")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(result.Columns, ",") != "id,value" || len(result.Rows) != 3 || result.Rows[0][1] != "a\tb" || result.Rows[1][1] != "NULL" || result.Rows[2][1] != "x\ny" {
		t.Fatalf("result = %#v", result)
	}
	if runner.databases[0] != "shop_db" || runner.tables[0] || runner.queryFlavor != compose.MySQLFlavorMariaDB {
		t.Fatalf("query target = %v %v %v", runner.databases, runner.tables, runner.queryFlavor)
	}
	login, password := runner.logins[0], runner.passwords[0]
	if !strings.HasPrefix(login, "rlws_") || len(password) < 32 || login == "root" || login == "shop" {
		t.Fatalf("login = %q", login)
	}
	setup, cleanup := runner.mysqlCalls[0], runner.mysqlCalls[len(runner.mysqlCalls)-1]
	account := "'" + login + "'@'127.0.0.1'"
	if !strings.Contains(setup, "CREATE USER "+account+" IDENTIFIED BY '"+password+"'") ||
		!strings.Contains(setup, "GRANT ALL PRIVILEGES ON `shop\\_db`.* TO "+account) {
		t.Fatalf("setup = %s", setup)
	}
	if strings.Contains(setup, "WITH GRANT OPTION") || cleanup != "DROP USER IF EXISTS "+account {
		t.Fatalf("cleanup = %s", cleanup)
	}
	for _, statement := range runner.mysqlCalls {
		if strings.Contains(statement, "KILL") {
			t.Fatal("killed connections after a successful query")
		}
	}
}

func TestMySQLWorkspaceQueryShapes(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	runner.output = ""
	if result, err := managed.RunDatabaseQuery(t.Context(), "shop_db", "UPDATE example SET value = 'new';"); err != nil || len(result.Columns) != 0 || result.Output != "" {
		t.Fatalf("statement without rows = %#v, %v", result, err)
	}
	runner.output = "+---+\n| a |\n+---+\n| 1 |\n+---+\n"
	result, err := managed.RunDatabaseQuery(t.Context(), "shop_db", "SELECT 1 a; SELECT 2 b;")
	if err != nil || result.Output != runner.output || len(result.Columns) != 0 || !runner.tables[len(runner.tables)-1] {
		t.Fatalf("script result = %#v, %v", result, err)
	}
	// A trailing semicolon does not make a statement a script.
	runner.output = "a\n1\n"
	if result, err = managed.RunDatabaseQuery(t.Context(), "shop_db", "SELECT 1 a;\n"); err != nil || len(result.Rows) != 1 || runner.tables[len(runner.tables)-1] {
		t.Fatalf("single statement = %#v, %v", result, err)
	}
	runner.output = "a\tb\n1\n"
	if result, err = managed.RunDatabaseQuery(t.Context(), "shop_db", "SELECT 1"); err != nil || result.Output != runner.output {
		t.Fatalf("ragged output = %#v, %v", result, err)
	}
	runner.output = "id\n" + strings.Repeat("1\n", 1001)
	if result, err = managed.RunDatabaseQuery(t.Context(), "shop_db", "SELECT 1"); err != nil || !result.Truncated || len(result.Rows) != 1000 {
		t.Fatalf("truncation = %v, %v", result.Truncated, err)
	}
}

func TestMySQLWorkspaceQueryFailureKillsSessionAndHidesDiagnostics(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	runner.queryErr = errors.New("sensitive SQL diagnostic")
	runner.mysqlFunc = func(sql string) (string, error) {
		if strings.HasPrefix(sql, "SELECT id FROM information_schema.processlist") {
			return "41\n42\n", nil
		}
		return "", nil
	}
	if _, err := managed.RunDatabaseQuery(t.Context(), "shop_db", "SELECT SLEEP(100)"); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("diagnostic leaked: %v", err)
	}
	statements := strings.Join(runner.mysqlCalls, "\n")
	for _, want := range []string{"WHERE user = '" + runner.logins[0] + "'", "KILL 41", "KILL 42", "DROP USER IF EXISTS"} {
		if !strings.Contains(statements, want) {
			t.Fatalf("missing %q in:\n%s", want, statements)
		}
	}
	if strings.Index(statements, "KILL 42") > strings.Index(statements, "DROP USER") {
		t.Fatal("account dropped before its connections were killed")
	}
}

func TestMySQLWorkspaceDropsAccountWhenSetupFails(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	runner.mysqlFunc = func(sql string) (string, error) {
		if strings.HasPrefix(sql, "CREATE USER") {
			return "", errors.New("sensitive")
		}
		return "", nil
	}
	if _, err := managed.RunDatabaseQuery(t.Context(), "shop_db", "SELECT 1"); err == nil {
		t.Fatal("ran a query without a session")
	}
	if len(runner.queries) != 0 || !strings.HasPrefix(runner.mysqlCalls[len(runner.mysqlCalls)-1], "DROP USER IF EXISTS") {
		t.Fatalf("calls = %v", runner.mysqlCalls)
	}
}

func TestMySQLWorkspaceRejectsInvalidInput(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	for _, sql := range []string{"", "  \n", "SELECT\x001", strings.Repeat("x", 64*1024+1)} {
		if _, err := managed.RunDatabaseQuery(t.Context(), "shop_db", sql); err == nil {
			t.Fatalf("accepted %q", sql[:min(len(sql), 10)])
		}
	}
	if _, err := managed.RunDatabaseQuery(t.Context(), "missing", "SELECT 1"); !errors.Is(err, application.ErrManagedDatabaseNotFound) {
		t.Fatalf("missing database error = %v", err)
	}
	if len(runner.queries) != 0 || len(runner.mysqlCalls) != 0 {
		t.Fatal("invalid input reached the engine")
	}
}

func TestMySQLWorkspaceDumpImport(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	if err := managed.ImportDatabaseDump(t.Context(), "shop_db", strings.NewReader("CREATE TABLE imported (id int);")); err != nil {
		t.Fatal(err)
	}
	if string(runner.imported) != "CREATE TABLE imported (id int);" || runner.databases[0] != "shop_db" || !strings.HasPrefix(runner.logins[0], "rlws_") {
		t.Fatalf("import = %q %v %v", runner.imported, runner.databases, runner.logins)
	}
	if last := runner.mysqlCalls[len(runner.mysqlCalls)-1]; !strings.HasPrefix(last, "DROP USER IF EXISTS") {
		t.Fatalf("import left its account behind: %s", last)
	}
	for _, contents := range []string{"", strings.Repeat("x", application.DatabaseDumpMaxBytes+1)} {
		if err := managed.ImportDatabaseDump(t.Context(), "shop_db", strings.NewReader(contents)); err == nil {
			t.Fatal("accepted invalid dump size")
		}
	}
	runner.importErr = errors.New("sensitive SQL diagnostic")
	if err := managed.ImportDatabaseDump(t.Context(), "shop_db", strings.NewReader("SELECT 1;")); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("import diagnostic leaked: %v", err)
	}
}

func TestMySQLWorkspaceRequiresProvisionedEngine(t *testing.T) {
	managed, runner := newMySQLWorkspaceService(t)
	if _, err := managed.repository.CreateManagedDatabase(t.Context(), application.ManagedDatabase{Name: "orphan", Owner: "orphan", Provider: application.ManagedDatabaseProviderMySQL}); err != nil {
		t.Fatal(err)
	}
	if _, err := managed.RunDatabaseQuery(t.Context(), "orphan", "SELECT 1"); !errors.Is(err, application.ErrManagedDatabaseEngineNotProvisioned) {
		t.Fatalf("query error = %v", err)
	}
	if _, _, err := managed.GetDatabaseWorkspace(t.Context(), "orphan"); !errors.Is(err, application.ErrManagedDatabaseEngineNotProvisioned) {
		t.Fatalf("workspace error = %v", err)
	}
	if len(runner.queries) != 0 {
		t.Fatal("queried an engine that was never started")
	}
}
