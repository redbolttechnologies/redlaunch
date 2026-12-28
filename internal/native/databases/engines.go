package databases

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/dbengine"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

const (
	loopback = "127.0.0.1"
	// clientUser is a Linux user without any files. It runs the clients that
	// receive SQL from people.
	clientUser = "redlaunch-sql"

	mysqlOptionFile = "/etc/mysql/redlaunch.cnf"

	adminOutputLimit = 1 << 20
	logLines         = 500
	maxLogs          = 2 << 20
)

// Engine describes one supported database engine.
type Engine struct {
	ID   string
	Name string
	// Source names where the packages come from.
	Source string
	Port   string
	// Majors lists the versions that can be installed, the default first.
	Majors []string

	driver dbengine.Driver
	// flavor is empty for PostgreSQL.
	flavor dbengine.MySQLFlavor
	// architectures limits where the vendor publishes packages.
	architectures []string

	keyURL string
	// host is the vendor's package server.
	host string
	// repository returns the server's path, suite, and component.
	repository func(release osRelease, major string) string
	// vendorPackages are taken from the vendor, serverPackages from nowhere else.
	vendorPackages string
	serverPackages string
	// packages are installed. The first one contains the server.
	packages func(major string) []string
	// purged are removed with the engine, when they are installed.
	purged func(major string) []string
	unit   func(major string) string
	// logFile is read as logUser. Without it the logs are in the journal.
	logFile func(major string) string
	logUser string
	// traces are files that show an existing installation.
	traces []string
	// files are the configuration written before the installation.
	files map[string]string
	// optionFile is one of files. MariaDB's client library, which other software
	// can need, otherwise makes MySQL read MariaDB's options.
	optionFile string
	// data is deleted with the engine.
	data []string
}

// Engines lists the supported engines in display order.
var Engines = []Engine{
	{
		ID: application.ManagedDatabaseProviderPostgres, Name: "PostgreSQL", Source: "PostgreSQL apt repository", Port: "5432",
		Majors: []string{"18", "17", "16"}, driver: dbengine.Postgres{},
		keyURL: "https://www.postgresql.org/media/keys/ACCC4CF8.asc", host: "apt.postgresql.org",
		repository:     func(r osRelease, _ string) string { return "/pub/repos/apt " + r.codename + "-pgdg main" },
		vendorPackages: "postgresql* libpq*", serverPackages: "postgresql-[0-9]*",
		packages: func(major string) []string { return []string{"postgresql-" + major, "postgresql-client-" + major} },
		purged: func(major string) []string {
			return []string{"postgresql-" + major, "postgresql-client-" + major, "postgresql-common"}
		},
		unit:    func(major string) string { return "postgresql@" + major + "-main.service" },
		logFile: func(major string) string { return "/var/log/postgresql/postgresql-" + major + "-main.log" }, logUser: "postgres",
		traces: []string{"/etc/postgresql/*/*", "/var/lib/postgresql/*/*", "/usr/lib/postgresql/*/bin/postgres"},
		// The panel creates the cluster itself, with a fixed encoding.
		files: map[string]string{"/etc/postgresql-common/createcluster.d/redlaunch.conf": "create_main_cluster = false\n"},
	},
	{
		ID: application.ManagedDatabaseProviderMariaDB, Name: "MariaDB", Source: "MariaDB apt repository", Port: "3306",
		Majors: []string{"11.8", "12.3"}, driver: dbengine.MySQL{}, flavor: dbengine.MySQLFlavorMariaDB,
		keyURL: "https://mariadb.org/mariadb_release_signing_key.pgp", host: "deb.mariadb.org",
		repository:     func(r osRelease, major string) string { return "/" + major + "/" + r.id + " " + r.codename + " main" },
		vendorPackages: "mariadb* libmariadb* galera* mysql-common", serverPackages: "mariadb-server*",
		packages: func(string) []string { return []string{"mariadb-server", "mariadb-client"} },
		purged: func(string) []string {
			return []string{"mariadb-server", "mariadb-server-core", "mariadb-client", "mariadb-client-core"}
		},
		unit:   func(string) string { return "mariadb.service" },
		traces: mysqlTraces,
		files:  map[string]string{"/etc/mysql/mariadb.conf.d/90-redlaunch.cnf": "[mysqld]\nbind-address = " + loopback + "\n"},
		// The package writes feedback.cnf itself and does not remove it.
		data: []string{"/var/lib/mysql", "/etc/mysql/mariadb.conf.d/90-redlaunch.cnf", "/etc/mysql/mariadb.conf.d/feedback.cnf"},
	},
	{
		ID: application.ManagedDatabaseProviderMySQL, Name: "MySQL", Source: "MySQL apt repository", Port: "3306",
		Majors: []string{"8.4", "9.7"}, driver: dbengine.MySQL{}, flavor: dbengine.MySQLFlavorMySQL, architectures: []string{"amd64"},
		keyURL: "https://repo.mysql.com/RPM-GPG-KEY-mysql-2025", host: "repo.mysql.com",
		repository: func(r osRelease, major string) string {
			return "/apt/" + r.id + " " + r.codename + " mysql-" + major + "-lts"
		},
		vendorPackages: "mysql* libmysql*", serverPackages: "mysql-server* mysql-community-server*",
		packages: func(string) []string { return []string{"mysql-community-server", "mysql-community-client"} },
		purged: func(string) []string {
			return []string{"mysql-community-server", "mysql-community-server-core", "mysql-client", "mysql-community-client", "mysql-community-client-core", "mysql-community-client-plugins"}
		},
		unit:    func(string) string { return "mysql.service" },
		logFile: func(string) string { return "/var/log/mysql/error.log" }, logUser: "mysql",
		traces: mysqlTraces,
		// MySQL listens on every address otherwise, from its first start.
		files: map[string]string{
			"/etc/mysql/conf.d/90-redlaunch.cnf": "[mysqld]\nbind-address = " + loopback + "\nmysqlx = OFF\n",
			mysqlOptionFile:                      "!includedir /etc/mysql/conf.d/\n!includedir /etc/mysql/mysql.conf.d/\n",
		},
		optionFile: mysqlOptionFile,
		data:       []string{"/var/lib/mysql", "/var/lib/mysql-files", "/var/lib/mysql-keyring", "/etc/mysql/conf.d/90-redlaunch.cnf", mysqlOptionFile},
	},
}

var mysqlTraces = []string{"/usr/sbin/mariadbd", "/usr/sbin/mysqld", "/usr/local/mysql", "/var/lib/mysql"}

// Find returns a supported engine.
func Find(id string) (Engine, error) {
	for _, engine := range Engines {
		if engine.ID == id {
			return engine, nil
		}
	}
	return Engine{}, application.ErrManagedDatabaseProviderInvalid
}

// Overview is everything the panel shows about one engine.
type Overview struct {
	Engine
	// State is empty, "installing", or "installed".
	State   string
	Major   string
	Version string
	// Update is the newer version that can be installed, or empty.
	Update    string
	CheckedAt time.Time
	Running   bool
	Databases int
	// Unavailable says why the engine cannot be installed.
	Unavailable string
}

// List returns every supported engine.
func (s *Service) List(ctx context.Context) ([]Overview, error) {
	saved, err := s.config.Store.DatabaseEngines(ctx)
	if err != nil {
		return nil, err
	}
	databases, err := s.config.Store.Databases(ctx)
	if err != nil {
		return nil, err
	}
	var result []Overview
	for _, engine := range Engines {
		overview := Overview{Engine: engine, Unavailable: s.unavailable(engine, saved)}
		for _, record := range saved {
			if record.Provider != engine.ID {
				continue
			}
			overview.State, overview.Major, overview.CheckedAt = record.State, record.Major, record.CheckedAt
			overview.Version = displayVersion(record.Version)
			if record.Available != record.Version {
				overview.Update = displayVersion(record.Available)
			}
			overview.Running = record.State == store.EngineInstalled && s.running(ctx, engine, record.Major)
		}
		for _, database := range databases {
			if database.Provider == engine.ID {
				overview.Databases++
			}
		}
		result = append(result, overview)
	}
	return result, nil
}

func (s *Service) unavailable(engine Engine, saved []store.DatabaseEngine) string {
	if len(engine.architectures) > 0 && !slices.Contains(engine.architectures, s.config.Architecture) {
		return engine.Name + " packages exist only for x86-64 servers."
	}
	for _, other := range saved {
		if engine.flavor != "" && other.Provider != engine.ID && other.Provider != application.ManagedDatabaseProviderPostgres {
			return "MariaDB and MySQL cannot be installed together."
		}
	}
	return ""
}

// displayVersion shortens a package version such as "1:11.8.10+maria~deb13".
func displayVersion(version string) string {
	if _, rest, found := strings.Cut(version, ":"); found {
		version = rest
	}
	if end := strings.IndexAny(version, "-+~"); end >= 0 {
		version = version[:end]
	}
	return version
}

// installed returns an engine that is ready for use.
func (s *Service) installed(ctx context.Context, provider string) (Engine, store.DatabaseEngine, error) {
	engine, record, err := s.record(ctx, provider)
	if err == nil && record.State != store.EngineInstalled {
		err = ErrNotInstalled
	}
	return engine, record, err
}

// record returns an engine with its record, which is empty when the panel never
// tried to install it.
func (s *Service) record(ctx context.Context, provider string) (Engine, store.DatabaseEngine, error) {
	engine, err := Find(provider)
	if err != nil {
		return Engine{}, store.DatabaseEngine{}, err
	}
	saved, err := s.config.Store.DatabaseEngines(ctx)
	if err != nil {
		return Engine{}, store.DatabaseEngine{}, err
	}
	for _, record := range saved {
		if record.Provider == provider {
			return engine, record, nil
		}
	}
	return engine, store.DatabaseEngine{}, nil
}

func (s *Service) running(ctx context.Context, engine Engine, major string) bool {
	_, err := s.config.Runner.Run(ctx, "systemctl", "is-active", "--quiet", engine.unit(major))
	return err == nil
}

// Control starts, stops, or restarts an engine.
func (s *Service) Control(ctx context.Context, provider, action string) error {
	if !slices.Contains([]string{"start", "stop", "restart"}, action) {
		return errors.New("unknown action")
	}
	engine, record, err := s.installed(ctx, provider)
	if err != nil {
		return err
	}
	release, err := s.lock(ctx, provider, lockWait)
	if err != nil {
		return err
	}
	defer release()
	s.admin.Lock()
	defer s.admin.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adminTimeout)
	defer cancel()
	if _, err := s.config.Runner.Run(ctx, "systemctl", action, engine.unit(record.Major)); err != nil {
		return fmt.Errorf("%s %s: %w", action, engine.Name, err)
	}
	if action == "stop" {
		return nil
	}
	return s.waitReady(ctx, engine, record.Major)
}

func (s *Service) waitReady(ctx context.Context, engine Engine, major string) error {
	run := s.sql(engine, major)
	for {
		_, err := run(ctx, "SELECT 1")
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s does not accept connections: %w", engine.Name, err)
		case <-time.After(s.readyInterval):
		}
	}
}

// Logs returns the newest log lines of an engine.
func (s *Service) Logs(ctx context.Context, provider string) (string, error) {
	engine, record, err := s.installed(ctx, provider)
	if err != nil {
		return "", err
	}
	lines := fmt.Sprintf("--lines=%d", logLines)
	output := &limitedBuffer{limit: maxLogs}
	if engine.logFile == nil {
		err = s.config.Runner.Execute(ctx, system.Command{Name: "journalctl", Output: output,
			Args: []string{"--unit=" + engine.unit(record.Major), "--output=short-iso", "--no-hostname", "--no-pager", "--quiet", "--all", lines}})
	} else {
		// The engine's user controls the directory, so reading as root could
		// follow a link to any file.
		err = s.config.Runner.Execute(ctx, system.Command{Name: "runuser", Output: output,
			Args: []string{"-u", engine.logUser, "--", "tail", lines, engine.logFile(record.Major)}})
	}
	if err != nil && !output.exceeded {
		return "", fmt.Errorf("read the %s log: %w", engine.Name, err)
	}
	return strings.ToValidUTF8(output.String(), "\ufffd"), nil
}

// sql runs statements as the engine's administrator. They travel on standard
// input, because other users can see the arguments of a process.
func (s *Service) sql(engine Engine, major string) dbengine.SQL {
	return func(ctx context.Context, statement string) (string, error) {
		output := &limitedBuffer{limit: adminOutputLimit}
		command := s.adminCommand(engine, major, "--tuples-only", "--no-align", "--dbname=postgres")
		if engine.flavor != "" {
			command = s.adminCommand(engine, major, "--batch", "--skip-column-names")
		}
		command.Input, command.Output = strings.NewReader(statement), output
		if err := s.config.Runner.Execute(ctx, command); err != nil {
			return "", err
		}
		return strings.TrimSpace(output.String()), nil
	}
}

const mysqlSocket = "--socket=/run/mysqld/mysqld.sock"

// adminCommand starts an engine's client over its local socket. No password is
// involved: the engines trust the Linux users postgres and root.
func (s *Service) adminCommand(engine Engine, major string, options ...string) system.Command {
	if engine.flavor == "" {
		return system.Command{
			Name: "runuser",
			Args: append([]string{"-u", "postgres", "--", postgresTool(major, "psql"), "--no-psqlrc", "--no-password", "--quiet", "--set=ON_ERROR_STOP=1", "--file=-"}, options...),
			// A failed statement is otherwise logged with its password.
			Env: []string{"PGCLIENTENCODING=UTF8", "PGOPTIONS=-c log_min_error_statement=panic -c log_statement=none"},
		}
	}
	client, _, _ := engine.flavor.Tools()
	return system.Command{Name: client, Args: append(mysqlArguments(), options...)}
}

func mysqlArguments() []string {
	return []string{"--no-defaults", "--protocol=socket", mysqlSocket, "--user=root", "--default-character-set=utf8mb4"}
}

// postgresTool avoids Debian's wrapper scripts, which select a version
// themselves.
func postgresTool(major, name string) string {
	return "/usr/lib/postgresql/" + major + "/bin/" + name
}

var errOutputLimit = errors.New("the output is too large")

// limitedBuffer fails when more than limit bytes are written to it, which ends
// the program that writes them.
type limitedBuffer struct {
	strings.Builder
	limit    int
	exceeded bool
}

var _ io.Writer = (*limitedBuffer)(nil)

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		b.exceeded = true
		return 0, errOutputLimit
	}
	return b.Builder.Write(p)
}
