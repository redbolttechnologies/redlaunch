package databases

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

// call is a command that received SQL or produced a file.
type call struct {
	system.Command
	input string
}

func (c call) line() string { return c.Name + " " + strings.Join(c.Args, " ") }

type fixture struct {
	*Service
	t     *testing.T
	store *store.Store
	root  string
	// commands ran without input, calls with it.
	commands []string
	calls    []call
	// respond answers a command. An empty result means the default.
	respond func(line, input string) (string, error)
	policy  string
	stopped bool
}

const policy = "mariadb-server:\n  Installed: 1:11.8.9+maria~deb13\n  Candidate: 1:11.8.10+maria~deb13\n  Version table:\n" +
	"     1:11.8.10+maria~deb13 990\n        990 https://deb.mariadb.org/11.8/debian trixie/main arm64 Packages\n" +
	" *** 1:11.8.9+maria~deb13 990\n        990 https://deb.mariadb.org/11.8/debian trixie/main arm64 Packages\n        100 /var/lib/dpkg/status\n"

const postgresPolicy = "postgresql-18:\n  Installed: 18.7-1.pgdg13+1\n  Candidate: 18.7-1.pgdg13+1\n  Version table:\n *** 18.7-1.pgdg13+1 990\n        990 https://apt.postgresql.org/pub/repos/apt trixie-pgdg/main arm64 Packages\n        100 /var/lib/dpkg/status\n"

func newFixture(t *testing.T) *fixture {
	t.Helper()
	database, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	f := &fixture{t: t, store: database, root: t.TempDir(), respond: func(string, string) (string, error) { return "", nil }}
	service, err := New(t.Context(), Config{Store: database, Runner: f, Architecture: "arm64", StateDirectory: t.TempDir(), Root: f.root,
		FetchKey: func(context.Context, string) ([]byte, error) {
			return []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\nkey"), nil
		},
		PortFree: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	service.readyInterval = time.Millisecond
	f.Service = service
	f.write("/etc/os-release", "ID=debian\nVERSION_CODENAME=trixie\n")
	return f
}

func (f *fixture) write(path, contents string) {
	f.t.Helper()
	path = filepath.Join(f.root, path)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(contents), 0o644)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) read(path string) string {
	contents, err := os.ReadFile(filepath.Join(f.root, path))
	if err != nil {
		return ""
	}
	return string(contents)
}

func (f *fixture) Run(_ context.Context, name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	f.commands = append(f.commands, line)
	if output, err := f.respond(line, ""); output != "" || err != nil {
		return output, err
	}
	switch {
	case strings.HasPrefix(line, "apt-cache policy postgresql"):
		return postgresPolicy, nil
	case strings.HasPrefix(line, "apt-cache policy"):
		if f.policy != "" {
			return f.policy, nil
		}
		return policy, nil
	case strings.HasPrefix(line, "systemctl is-active") && f.stopped, strings.HasPrefix(line, "id "):
		return "", errors.New("exit status 1")
	case strings.HasPrefix(line, "dpkg-query"):
		return "installed", nil
	}
	return "", nil
}

func (f *fixture) Execute(_ context.Context, command system.Command) error {
	var input []byte
	if command.Input != nil {
		input, _ = io.ReadAll(command.Input)
	}
	made := call{Command: command, input: string(input)}
	f.calls = append(f.calls, made)
	output, err := f.respond(made.line(), made.input)
	if err != nil {
		return err
	}
	if output == "" {
		switch {
		case strings.Contains(made.input, "SHOW listen_addresses"):
			output = "localhost\n5432"
		case strings.Contains(made.input, "@@bind_address"):
			output = "127.0.0.1\n3306"
		case strings.Contains(made.input, "count(*)"):
			output = "0"
		case strings.Contains(made.line(), "dump"):
			output = "-- dump"
		case strings.Contains(made.input, "SELECT CASE"), strings.Contains(made.input, "rolsuper"):
			output = "f"
		}
	}
	if command.Output == nil {
		return nil
	}
	_, err = io.WriteString(command.Output, output)
	return err
}

// finish waits for the running job and returns its error.
func (f *fixture) finish(err error) error {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.Wait(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	progress, _ := f.Progress()
	return progress.Err
}

func (f *fixture) install(provider, major string) {
	f.t.Helper()
	if err := f.finish(f.Install(f.t.Context(), provider, major)); err != nil {
		f.t.Fatalf("install %s: %v", provider, err)
	}
}

func (f *fixture) create(provider, name, owner string) {
	f.t.Helper()
	if _, err := f.Create(f.t.Context(), provider, name, owner); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) ran(part string) int {
	return slices.IndexFunc(f.commands, func(line string) bool { return strings.Contains(line, part) })
}

func (f *fixture) sent(part string) bool {
	return slices.ContainsFunc(f.calls, func(c call) bool { return strings.Contains(c.input, part) })
}

func TestInstallPostgres(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	for path, want := range map[string]string{
		"/etc/apt/sources.list.d/redlaunch-postgres.list":       "deb [arch=arm64 signed-by=/etc/apt/keyrings/redlaunch-postgres.asc] https://apt.postgresql.org/pub/repos/apt trixie-pgdg main",
		"/etc/apt/preferences.d/redlaunch-postgres":             "Package: postgresql-[0-9]*\nPin: release *\nPin-Priority: -1",
		"/etc/postgresql-common/createcluster.d/redlaunch.conf": "create_main_cluster = false",
		"/etc/postgresql/18/main/pg_hba.conf":                   "local all all      peer map=redlaunch",
		"/etc/postgresql/18/main/conf.d/redlaunch.conf":         "listen_addresses = 'localhost'",
		"/etc/apt/keyrings/redlaunch-postgres.asc":              "BEGIN PGP PUBLIC KEY",
		"/etc/postgresql/18/main/pg_ident.conf":                 "redlaunch redlaunch-sql all",
	} {
		if !strings.Contains(f.read(path), want) {
			t.Errorf("%s = %q", path, f.read(path))
		}
	}
	// A repository that does not work must not fall back to other packages.
	if f.ran("APT::Update::Error-Mode=any update") < 0 || f.ran("install -y --no-install-recommends postgresql-18 postgresql-client-18") < f.ran("Error-Mode=any") {
		t.Errorf("commands %q", f.commands)
	}
	engines, err := f.List(t.Context())
	if err != nil || engines[0].State != "installed" || engines[0].Version != "18.7" || engines[0].Update != "" || !engines[0].Running {
		t.Errorf("engine %+v, %v", engines[0], err)
	}
	if err := f.Install(t.Context(), "postgres", "18"); !errors.Is(err, ErrInstalled) {
		t.Errorf("second installation: %v", err)
	}
}

func TestInstallConfiguresMariaDBFirst(t *testing.T) {
	f := newFixture(t)
	f.respond = func(line, _ string) (string, error) {
		if strings.Contains(line, "install -y") && !strings.Contains(f.read("/etc/mysql/mariadb.conf.d/90-redlaunch.cnf"), "bind-address = 127.0.0.1") {
			return "", errors.New("the package was installed without a safe address")
		}
		return "", nil
	}
	f.install("mariadb", "11.8")
	engines, _ := f.List(t.Context())
	if engines[1].Version != "11.8.9" || engines[1].Update != "11.8.10" {
		t.Errorf("engine %+v", engines[1])
	}
	var unavailable *UnavailableError
	if err := f.Install(t.Context(), "mysql", "8.4"); !errors.As(err, &unavailable) || !strings.Contains(unavailable.Reason, "x86-64") {
		t.Errorf("MySQL on arm64: %v", err)
	}
	f.config.Architecture = "amd64"
	if err := f.Install(t.Context(), "mysql", "8.4"); !errors.As(err, &unavailable) || !strings.Contains(unavailable.Reason, "together") {
		t.Errorf("MySQL next to MariaDB: %v", err)
	}
}

func TestInstallRefusals(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*fixture)
		want    string
	}{
		"existing data": {func(f *fixture) { f.write("/var/lib/mysql/ibdata1", "") }, "already exists on this server"},
		"used port":     {func(f *fixture) { f.config.PortFree = func(string) error { return errors.New("used") } }, "port 3306 is already in use"},
		"wrong key": {func(f *fixture) {
			f.config.FetchKey = func(context.Context, string) ([]byte, error) { return []byte("<html>"), nil }
		}, "unexpected response"},
		"hostile system": {func(f *fixture) { f.write("/etc/os-release", "ID=debian\nVERSION_CODENAME=\"x main\"\n") }, "identify the operating system"},
		"broken repository": {func(f *fixture) {
			f.respond = func(line, _ string) (string, error) {
				if strings.HasSuffix(line, "update") {
					return "", errors.New("404")
				}
				return "", nil
			}
		}, "update the package lists"},
		"other origin": {func(f *fixture) {
			f.policy = "mariadb-server:\n  Installed: 11.8.1\n  Candidate: 11.8.1\n  Version table:\n *** 11.8.1 500\n        500 http://deb.debian.org/debian trixie/main arm64 Packages\n"
		}, "did not come from deb.mariadb.org"},
		"public address": {func(f *fixture) {
			f.respond = func(_, input string) (string, error) {
				if strings.Contains(input, "@@bind_address") {
					return "*\n3306", nil
				}
				return "", nil
			}
		}, "listens on an unexpected address"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			test.prepare(f)
			err := f.finish(f.Install(t.Context(), "mariadb", "11.8"))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v", err)
			}
			if name == "public address" && f.ran("systemctl disable --now mariadb.service") < 0 {
				t.Error("the engine still runs")
			}
			if engines, _ := f.List(t.Context()); engines[1].State == "installed" {
				t.Error("the engine counts as installed")
			}
			if _, err := f.Create(t.Context(), "mariadb", "shop", "owner"); !errors.Is(err, ErrNotInstalled) {
				t.Errorf("create: %v", err)
			}
		})
	}
	f := newFixture(t)
	for _, major := range []string{"", "10.6", "18; rm"} {
		if err := f.Install(t.Context(), "mariadb", major); !errors.Is(err, ErrVersion) {
			t.Errorf("version %q: %v", major, err)
		}
	}
}

func TestRemove(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	f.write("/etc/postgresql/18/main/postgresql.conf", "")
	f.create("postgres", "shop", "owner")
	if err := f.Remove(t.Context(), "postgres"); !errors.Is(err, ErrInUse) {
		t.Errorf("engine in use: %v", err)
	}
	if err := f.Delete(t.Context(), "shop"); err != nil {
		t.Fatal(err)
	}
	f.respond = func(_, input string) (string, error) {
		if strings.Contains(input, "count(*)") {
			return "1", nil
		}
		return "", nil
	}
	if err := f.Remove(t.Context(), "postgres"); !errors.Is(err, ErrUnmanagedDatabases) || f.ran("purge") >= 0 {
		t.Errorf("engine with a foreign database: %v", err)
	}
	f.respond = func(string, string) (string, error) { return "", nil }
	if err := f.finish(f.Remove(t.Context(), "postgres")); err != nil {
		t.Fatal(err)
	}
	if f.ran("pg_dropcluster --stop 18 main") < 0 || f.ran("purge -y postgresql-18") < 0 {
		t.Errorf("commands %q", f.commands)
	}
	for _, path := range []string{"/etc/postgresql/18/main", "/etc/apt/sources.list.d/redlaunch-postgres.list", "/etc/apt/preferences.d/redlaunch-postgres"} {
		if _, err := os.Lstat(filepath.Join(f.root, path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists", path)
		}
	}
	if users, _ := f.Users(t.Context()); len(users) != 0 {
		t.Errorf("users %+v", users)
	}
	// Nothing that is left may prevent another installation.
	f.install("postgres", "17")
}

func TestUpdate(t *testing.T) {
	f := newFixture(t)
	f.install("mariadb", "11.8")
	f.policy = strings.Replace(strings.ReplaceAll(policy, "11.8.9", "11.8.10"), "     1:11.8.10+maria~deb13 990\n        990 https://deb.mariadb.org/11.8/debian trixie/main arm64 Packages\n", "", 1)
	if err := f.finish(f.Update(t.Context(), "mariadb")); err != nil {
		t.Fatal(err)
	}
	if err := f.Update(t.Context(), "mariadb"); !errors.Is(err, ErrUpToDate) {
		t.Errorf("second update: %v", err)
	}
}

func TestCreate(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	f.calls = nil
	credentials, err := f.Create(t.Context(), "postgres", "shop", "owner")
	if err != nil || credentials == nil || len(credentials.Password) < 20 || credentials.URI != "postgresql://owner:"+credentials.Password+"@127.0.0.1:5432/shop" {
		t.Fatalf("credentials %+v, %v", credentials, err)
	}
	if !f.sent(credentials.Password) {
		t.Error("the password was not set")
	}
	for _, made := range f.calls {
		if strings.Contains(made.line()+strings.Join(made.Env, " "), credentials.Password) {
			t.Errorf("other users can see the password: %s", made.line())
		}
	}
	if again, err := f.Create(t.Context(), "postgres", "blog", "owner"); err != nil || again != nil {
		t.Errorf("existing owner: %+v, %v", again, err)
	}
	for _, test := range []struct {
		provider, name, owner string
		want                  error
	}{
		{"postgres", "shop", "owner", application.ErrManagedDatabaseAlreadyExists},
		{"mariadb", "news", "writer", ErrNotInstalled},
		{"postgres", "template1", "owner", ErrNameReserved},
		{"postgres", "news", "postgres", ErrNameReserved},
		{"postgres", "../news", "owner", nil},
		{"postgres", "news", `x"; DROP`, nil},
		{"postgres", "-news", "owner", nil},
	} {
		if _, err := f.Create(t.Context(), test.provider, test.name, test.owner); err == nil || test.want != nil && !errors.Is(err, test.want) {
			t.Errorf("%s of %s: %v", test.name, test.owner, err)
		}
	}
	f.stopped = true
	if _, err := f.Create(t.Context(), "postgres", "news", "owner"); !errors.Is(err, ErrNotRunning) {
		t.Errorf("stopped engine: %v", err)
	}
}

func TestCreateFailureLeavesNothing(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	f.respond = func(_, input string) (string, error) {
		if strings.HasPrefix(input, "REVOKE CONNECT") {
			return "", errors.New("no space left")
		}
		return "", nil
	}
	if _, err := f.Create(t.Context(), "postgres", "shop", "owner"); err == nil {
		t.Fatal("no error")
	}
	if !f.sent(`DROP DATABASE "shop"`) || !f.sent(`DROP ROLE`) {
		t.Error("the database or its owner was not removed")
	}
	users, _ := f.Users(t.Context())
	if databases, _ := f.Databases(t.Context()); len(databases)+len(users) != 0 {
		t.Errorf("%+v, %+v", databases, users)
	}
}

func TestUsers(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	f.install("mariadb", "11.8")
	f.create("postgres", "shop", "owner")
	f.create("postgres", "blog", "owner")
	f.create("mariadb", "wiki", "writer")
	if _, err := f.CreateUser(t.Context(), "postgres", "reader", []string{"shop"}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetAccess(t.Context(), "reader", []string{"wiki"}); !errors.Is(err, application.ErrManagedDatabaseNotFound) {
		t.Errorf("access to another engine: %v", err)
	}
	f.calls = nil
	if err := f.SetAccess(t.Context(), "reader", []string{"blog"}); err != nil {
		t.Fatal(err)
	}
	if !f.sent(`GRANT ALL PRIVILEGES ON DATABASE "blog" TO "reader"`) || !f.sent(`REVOKE ALL PRIVILEGES ON DATABASE "shop" FROM "reader"`) {
		t.Errorf("calls %+v", f.calls)
	}
	if err := f.DeleteUser(t.Context(), "owner"); !errors.Is(err, application.ErrManagedDatabaseUserOwnsDatabase) {
		t.Errorf("owner: %v", err)
	}
	if _, err := f.Create(t.Context(), "postgres", "news", "writer"); !errors.Is(err, application.ErrManagedDatabaseProviderMismatch) {
		t.Errorf("owner of another engine: %v", err)
	}
	// Somebody created this login by hand.
	f.respond = func(_, input string) (string, error) {
		if strings.Contains(input, "pg_roles WHERE rolname = 'manual'") {
			return "1", nil
		}
		return "", nil
	}
	if _, err := f.CreateUser(t.Context(), "postgres", "manual", nil); !errors.Is(err, ErrUserUnmanaged) {
		t.Errorf("foreign login: %v", err)
	}
	if err := f.DeleteUser(t.Context(), "reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ResetPassword(t.Context(), "reader"); !errors.Is(err, application.ErrManagedDatabaseUserNotFound) {
		t.Errorf("deleted user: %v", err)
	}
}
