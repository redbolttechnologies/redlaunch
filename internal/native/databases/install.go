package databases

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/native/job"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

const (
	packageTimeout = 20 * time.Minute
	readyTimeout   = 2 * time.Minute
	checkInterval  = 24 * time.Hour
	maxKeySize     = 64 << 10
)

var (
	// ErrInstalled means the engine is installed already.
	ErrInstalled = errors.New("the database engine is already installed")
	// ErrVersion means the version cannot be installed.
	ErrVersion = errors.New("this version is not available")
	// ErrUpToDate means there is no newer version.
	ErrUpToDate = errors.New("the newest version is already installed")
	// ErrUnmanagedDatabases means the engine contains databases that were
	// created without the panel.
	ErrUnmanagedDatabases = errors.New("the engine contains databases that were not created by Redlaunch Native")
	// ErrInUse means managed databases still use the engine.
	ErrInUse = errors.New("the engine still has databases")
)

// UnavailableError says why an engine cannot be installed on this server.
type UnavailableError struct{ Reason string }

func (e *UnavailableError) Error() string { return e.Reason }

// Install installs an engine in the background, or repeats an installation that
// did not finish.
func (s *Service) Install(ctx context.Context, provider, major string) error {
	engine, record, err := s.record(ctx, provider)
	if err != nil {
		return err
	}
	if record.State == store.EngineInstalled {
		return ErrInstalled
	}
	if !slices.Contains(engine.Majors, major) || record.Major != "" && record.Major != major {
		return ErrVersion
	}
	saved, err := s.config.Store.DatabaseEngines(ctx)
	if err != nil {
		return err
	}
	if reason := s.unavailable(engine, saved); reason != "" {
		return &UnavailableError{reason}
	}
	return s.startPackages(ctx, "Installing "+engine.Name+" "+major, engine, []job.Step{
		{Label: "Check the server", Run: func(ctx context.Context) error { return s.checkServer(ctx, engine, record, major) }},
		{Label: "Add the package repository", Run: func(ctx context.Context) error { return s.addRepository(ctx, engine, major) }},
		{Label: "Install " + engine.Name, Run: func(ctx context.Context) error { return s.installPackages(ctx, engine, major) }},
		{Label: "Configure and check", Run: func(ctx context.Context) error { return s.finishInstallation(ctx, engine, major) }},
	})
}

// startPackages runs a job that uses the package manager. It does not stop with
// the panel, because an interruption can leave the server half configured.
func (s *Service) startPackages(ctx context.Context, title string, engine Engine, steps []job.Step) error {
	return s.start(context.WithoutCancel(ctx), title, engine, packageTimeout, func(run func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			s.packages.Lock()
			defer s.packages.Unlock()
			return run(ctx)
		}
	}, steps)
}

// start runs a job that has an engine for itself.
func (s *Service) start(ctx context.Context, title string, engine Engine, timeout time.Duration, wrapStep func(func(context.Context) error) func(context.Context) error, steps []job.Step) error {
	release, err := s.lock(ctx, engine.ID, lockWait)
	if err != nil {
		return err
	}
	for i, step := range steps {
		run := wrapStep(step.Run)
		steps[i].Run = func(ctx context.Context) error {
			err := run(ctx)
			if err != nil || i == len(steps)-1 {
				release()
			}
			return err
		}
	}
	if err := s.jobs.Start(ctx, title, timeout, steps); err != nil {
		release()
		return err
	}
	return nil
}

// checkServer refuses an engine that the panel did not install.
func (s *Service) checkServer(ctx context.Context, engine Engine, record store.DatabaseEngine, major string) error {
	if record.State == "" {
		for _, trace := range engine.traces {
			if matches, _ := filepath.Glob(s.path(trace)); len(matches) > 0 {
				return fmt.Errorf("a database engine or its data already exists on this server: %s. Redlaunch Native does not change it", matches[0])
			}
		}
		if err := s.config.PortFree(engine.Port); err != nil {
			return fmt.Errorf("port %s is already in use", engine.Port)
		}
	}
	return s.config.Store.SaveDatabaseEngine(ctx, store.DatabaseEngine{Provider: engine.ID, Major: major, State: store.EngineInstalling})
}

type osRelease struct{ id, codename string }

func (s *Service) osRelease() (osRelease, error) {
	contents, err := os.ReadFile(s.path("/etc/os-release"))
	if err != nil {
		return osRelease{}, fmt.Errorf("identify the operating system: %w", err)
	}
	values := map[string]string{}
	for line := range strings.Lines(string(contents)) {
		if key, value, found := strings.Cut(strings.TrimSpace(line), "="); found {
			values[key] = strings.Trim(value, `"'`)
		}
	}
	release := osRelease{id: values["ID"], codename: values["VERSION_CODENAME"]}
	if !osNamePattern.MatchString(release.id) || !osNamePattern.MatchString(release.codename) {
		return osRelease{}, errors.New("identify the operating system: unexpected contents of /etc/os-release")
	}
	return release, nil
}

var osNamePattern = regexp.MustCompile(`^[a-z]+$`)

func (e Engine) aptFiles() (key, list, preferences string) {
	return "/etc/apt/keyrings/redlaunch-" + e.ID + ".asc", "/etc/apt/sources.list.d/redlaunch-" + e.ID + ".list", "/etc/apt/preferences.d/redlaunch-" + e.ID
}

// addRepository also pins the packages. Otherwise apt can silently install the
// distribution's version when the vendor's repository does not work.
func (s *Service) addRepository(ctx context.Context, engine Engine, major string) error {
	release, err := s.osRelease()
	if err != nil {
		return err
	}
	key, err := s.config.FetchKey(ctx, engine.keyURL)
	if err != nil {
		return fmt.Errorf("download the signing key: %w", err)
	}
	if !bytes.HasPrefix(bytes.TrimSpace(key), []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----")) {
		return errors.New("download the signing key: unexpected response")
	}
	keyFile, list, preferences := engine.aptFiles()
	files := map[string]string{
		keyFile: string(key),
		list:    "deb [arch=" + s.config.Architecture + " signed-by=" + keyFile + "] https://" + engine.host + engine.repository(release, major) + "\n",
		preferences: "Package: " + engine.vendorPackages + "\nPin: origin \"" + engine.host + "\"\nPin-Priority: 990\n\n" +
			"Package: " + engine.serverPackages + "\nPin: release *\nPin-Priority: -1\n\n" +
			"Package: *\nPin: origin \"" + engine.host + "\"\nPin-Priority: 100\n",
	}
	for path, contents := range files {
		if err := system.WriteFile(s.path(path), contents, 0o644); err != nil {
			return fmt.Errorf("configure the package repository: %w", err)
		}
	}
	return s.updateLists(ctx)
}

func (s *Service) updateLists(ctx context.Context) error {
	// By default apt reports success when a repository cannot be used.
	_, err := s.config.Runner.Run(ctx, "apt-get", "-o", "DPkg::Lock::Timeout=120", "-o", "APT::Update::Error-Mode=any", "update")
	return wrap("update the package lists", err)
}

func (s *Service) installPackages(ctx context.Context, engine Engine, major string) error {
	for path, contents := range engine.files {
		if err := system.WriteFile(s.path(path), contents, 0o644); err != nil {
			return fmt.Errorf("configure %s: %w", engine.Name, err)
		}
	}
	if engine.optionFile != "" {
		if _, err := s.config.Runner.Run(ctx, "update-alternatives", "--install", "/etc/mysql/my.cnf", "my.cnf", engine.optionFile, "1000"); err != nil {
			return fmt.Errorf("configure %s: %w", engine.Name, err)
		}
	}
	if err := s.aptInstall(ctx, engine.packages(major)...); err != nil {
		return err
	}
	_, _, err := s.packageVersions(ctx, engine, major)
	return err
}

func (s *Service) aptInstall(ctx context.Context, packages ...string) error {
	_, err := s.config.Runner.Run(ctx, "apt-get", append([]string{"-o", "DPkg::Lock::Timeout=120", "-o", "Dpkg::Options::=--force-confold",
		"install", "-y", "--no-install-recommends"}, packages...)...)
	return wrap("install the packages", err)
}

func (s *Service) finishInstallation(ctx context.Context, engine Engine, major string) error {
	if err := s.ensureClientUser(ctx); err != nil {
		return err
	}
	if engine.flavor == "" {
		if err := s.configurePostgres(ctx, engine, major); err != nil {
			return err
		}
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "enable", "--now", engine.unit(major)); err != nil {
		return fmt.Errorf("start %s: %w", engine.Name, err)
	}
	ready, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	if err := s.waitReady(ready, engine, major); err != nil {
		return err
	}
	if err := s.checkAddress(ctx, engine, major); err != nil {
		return err
	}
	version, available, err := s.packageVersions(ctx, engine, major)
	if err != nil {
		return err
	}
	return s.config.Store.SaveDatabaseEngine(ctx, store.DatabaseEngine{Provider: engine.ID, Major: major, State: store.EngineInstalled,
		Version: version, Available: available, CheckedAt: time.Now()})
}

// ensureClientUser creates the user that runs people's SQL clients. It owns
// nothing, and only PostgreSQL's socket accepts it.
func (s *Service) ensureClientUser(ctx context.Context) error {
	if _, err := s.config.Runner.Run(ctx, "id", "-u", clientUser); err == nil {
		return nil
	}
	_, err := s.config.Runner.Run(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", "/nonexistent",
		"--shell", "/usr/sbin/nologin", "--comment", "Redlaunch SQL workspace", clientUser)
	return wrap("create the user "+clientUser, err)
}

// The panel's SQL client can log in as every role except postgres, so the
// workspace runs with the rights of a database's owner. Everybody else needs a
// password.
const (
	postgresAccess = `# Written by Redlaunch Native.
local all postgres peer
local all all      peer map=redlaunch
host  all all      127.0.0.1/32 scram-sha-256
host  all all      ::1/128      scram-sha-256
`
	postgresUsers = "# Written by Redlaunch Native.\nredlaunch " + clientUser + " all\n"

	postgresSettings = "# Written by Redlaunch Native.\nlisten_addresses = 'localhost'\npassword_encryption = 'scram-sha-256'\n"
)

func (s *Service) configurePostgres(ctx context.Context, engine Engine, major string) error {
	directory := "/etc/postgresql/" + major + "/main"
	if _, err := os.Lstat(s.path(directory + "/postgresql.conf")); errors.Is(err, os.ErrNotExist) {
		if _, err := s.config.Runner.Run(ctx, "pg_createcluster", major, "main", "--port="+engine.Port, "--locale=C.UTF-8", "--encoding=UTF8"); err != nil {
			return fmt.Errorf("create the PostgreSQL cluster: %w", err)
		}
	} else if err != nil {
		return err
	}
	for name, contents := range map[string]string{"pg_hba.conf": postgresAccess, "pg_ident.conf": postgresUsers, "conf.d/redlaunch.conf": postgresSettings} {
		if err := system.WriteFile(s.path(filepath.Join(directory, name)), contents, 0o644); err != nil {
			return fmt.Errorf("configure PostgreSQL: %w", err)
		}
	}
	// Debian generates the units from the existing clusters.
	if _, err := s.config.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd: %w", err)
	}
	// A repeated installation can find the cluster running.
	_, err := s.config.Runner.Run(ctx, "systemctl", "restart", engine.unit(major))
	return wrap("start PostgreSQL", err)
}

// checkAddress makes sure that the engine cannot be reached from outside.
func (s *Service) checkAddress(ctx context.Context, engine Engine, major string) error {
	statement, expected := "SHOW listen_addresses; SHOW port;", "localhost\n"+engine.Port
	if engine.flavor != "" {
		statement, expected = "SELECT @@bind_address; SELECT @@port;", loopback+"\n"+engine.Port
	}
	output, err := s.sql(engine, major)(ctx, statement)
	if err != nil {
		return fmt.Errorf("check the address of %s: %w", engine.Name, err)
	}
	if output != expected {
		_, stopErr := s.config.Runner.Run(ctx, "systemctl", "disable", "--now", engine.unit(major))
		return errors.Join(fmt.Errorf("%s was stopped, because it listens on an unexpected address: %s", engine.Name, strings.ReplaceAll(output, "\n", ":")), stopErr)
	}
	return nil
}

// packageVersions returns the installed and the newest version of an engine. It
// fails when the installed version did not come from the vendor.
func (s *Service) packageVersions(ctx context.Context, engine Engine, major string) (installed, available string, err error) {
	output, err := s.config.Runner.Run(ctx, "apt-cache", "policy", engine.packages(major)[0])
	if err != nil {
		return "", "", fmt.Errorf("read the package version: %w", err)
	}
	fromVendor, inInstalled := false, false
	for line := range strings.Lines(output) {
		line = strings.TrimSpace(line)
		fields := strings.Fields(line)
		switch {
		case strings.HasPrefix(line, "Installed: "):
			installed = strings.TrimPrefix(line, "Installed: ")
		case strings.HasPrefix(line, "Candidate: "):
			available = strings.TrimPrefix(line, "Candidate: ")
		case strings.HasPrefix(line, "*** "):
			inInstalled = true
		case len(fields) == 2:
			// Another version starts here.
			inInstalled = false
		case inInstalled && len(fields) > 2 && strings.HasPrefix(fields[1], "https://"+engine.host+"/"):
			fromVendor = true
		}
	}
	if installed == "" || installed == "(none)" {
		return "", "", fmt.Errorf("%s was not installed", engine.Name)
	}
	if !fromVendor && available == installed {
		return "", "", fmt.Errorf("the installed %s %s did not come from %s", engine.Name, installed, engine.host)
	}
	return installed, available, nil
}

// Check looks for newer versions of the installed engines.
func (s *Service) Check(ctx context.Context) error {
	s.packages.Lock()
	defer s.packages.Unlock()
	saved, err := s.config.Store.DatabaseEngines(ctx)
	if err != nil || !slices.ContainsFunc(saved, isInstalled) {
		return err
	}
	if err := s.updateLists(ctx); err != nil {
		return err
	}
	return s.refreshVersions(ctx)
}

func isInstalled(engine store.DatabaseEngine) bool { return engine.State == store.EngineInstalled }

func (s *Service) refreshVersions(ctx context.Context) error {
	saved, err := s.config.Store.DatabaseEngines(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, record := range saved {
		engine, err := Find(record.Provider)
		if err != nil || !isInstalled(record) {
			continue
		}
		record.Version, record.Available, err = s.packageVersions(ctx, engine, record.Major)
		if err == nil {
			record.CheckedAt = time.Now()
			err = s.config.Store.SaveDatabaseEngine(ctx, record)
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// CheckDaily looks for newer versions once a day until ctx ends. Nothing is
// installed. Errors are passed to report.
func (s *Service) CheckDaily(ctx context.Context, report func(error)) {
	for {
		saved, err := s.config.Store.DatabaseEngines(ctx)
		if slices.ContainsFunc(saved, func(e store.DatabaseEngine) bool { return isInstalled(e) && time.Since(e.CheckedAt) >= checkInterval }) {
			err = s.Check(ctx)
		}
		if err != nil && ctx.Err() == nil {
			report(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}

// Update installs the newest version within the engine's major version. The
// engine restarts.
func (s *Service) Update(ctx context.Context, provider string) error {
	engine, record, err := s.installed(ctx, provider)
	if err != nil {
		return err
	}
	if record.Available == record.Version {
		return ErrUpToDate
	}
	return s.startPackages(ctx, "Updating "+engine.Name+" to "+displayVersion(record.Available), engine, []job.Step{
		{Label: "Read the package lists", Run: s.updateLists},
		{Label: "Install the update", Run: func(ctx context.Context) error { return s.aptInstall(ctx, engine.packages(record.Major)...) }},
		{Label: "Check " + engine.Name, Run: func(ctx context.Context) error {
			ready, cancel := context.WithTimeout(ctx, readyTimeout)
			defer cancel()
			// The packages are updated even when the engine does not start.
			return errors.Join(s.waitReady(ready, engine, record.Major), s.refreshVersions(ctx))
		}},
	})
}

// Remove uninstalls an engine that has no databases, or cleans up after an
// installation that failed.
func (s *Service) Remove(ctx context.Context, provider string) error {
	engine, record, err := s.record(ctx, provider)
	if err != nil {
		return err
	}
	if record.State == "" {
		return ErrNotInstalled
	}
	databases, err := s.config.Store.Databases(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(databases, func(d application.ManagedDatabase) bool { return d.Provider == provider }) {
		return ErrInUse
	}
	if engine.flavor == "" {
		// Removing the packages would affect every cluster of the server.
		clusters, _ := filepath.Glob(s.path("/etc/postgresql/*/*"))
		if len(clusters) > 1 {
			return ErrUnmanagedDatabases
		}
	}
	if record.State == store.EngineInstalled {
		if !s.running(ctx, engine, record.Major) {
			return ErrNotRunning
		}
		if err := s.requireEmpty(ctx, engine, record.Major); err != nil {
			return err
		}
	}
	return s.startPackages(ctx, "Removing "+engine.Name, engine, []job.Step{
		{Label: "Remove the packages", Run: func(ctx context.Context) error {
			// A database could have been created while the job was waiting.
			// From here on the panel does not use the engine anymore.
			s.admin.Lock()
			defer s.admin.Unlock()
			if record.State == store.EngineInstalled {
				if err := s.requireEmpty(ctx, engine, record.Major); err != nil {
					return err
				}
			}
			if err := s.config.Store.SaveDatabaseEngine(ctx, store.DatabaseEngine{Provider: engine.ID, Major: record.Major, State: store.EngineInstalling}); err != nil {
				return err
			}
			return s.purge(ctx, engine, record.Major)
		}},
		{Label: "Remove the data and configuration", Run: func(ctx context.Context) error { return s.removeFiles(ctx, engine) }},
	})
}

// requireEmpty looks into the engine itself, because removing it deletes all of
// its data.
func (s *Service) requireEmpty(ctx context.Context, engine Engine, major string) error {
	statement := "SELECT count(*) FROM pg_database WHERE datname NOT IN ('postgres', 'template0', 'template1')"
	if engine.flavor != "" {
		statement = "SELECT count(*) FROM information_schema.schemata WHERE schema_name NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')"
	}
	count, err := s.sql(engine, major)(ctx, statement)
	if err != nil {
		return fmt.Errorf("list the databases of %s: %w", engine.Name, err)
	}
	if count != "0" {
		return ErrUnmanagedDatabases
	}
	return nil
}

func (s *Service) purge(ctx context.Context, engine Engine, major string) error {
	// The unit does not exist when the installation failed early.
	_, _ = s.config.Runner.Run(ctx, "systemctl", "disable", "--now", engine.unit(major))
	if engine.flavor == "" {
		configuration := "/etc/postgresql/" + major + "/main"
		if _, err := os.Lstat(s.path(configuration + "/postgresql.conf")); err == nil {
			if _, err := s.config.Runner.Run(ctx, "pg_dropcluster", "--stop", major, "main"); err != nil {
				return fmt.Errorf("delete the PostgreSQL cluster: %w", err)
			}
		}
		// The command keeps the files that it did not create.
		if err := os.RemoveAll(s.path(configuration)); err != nil {
			return fmt.Errorf("delete the PostgreSQL configuration: %w", err)
		}
	}
	if engine.optionFile != "" {
		_, _ = s.config.Runner.Run(ctx, "update-alternatives", "--remove", "my.cnf", engine.optionFile)
	}
	var installed []string
	for _, name := range engine.purged(major) {
		// The command fails for packages the server does not know.
		status, err := s.config.Runner.Run(ctx, "dpkg-query", "-W", "-f=${db:Status-Status}", name)
		if err == nil && strings.TrimSpace(status) != "not-installed" {
			installed = append(installed, name)
		}
	}
	if len(installed) == 0 {
		return nil
	}
	_, err := s.config.Runner.Run(ctx, "apt-get", append([]string{"-o", "DPkg::Lock::Timeout=120", "purge", "-y"}, installed...)...)
	return wrap("remove the packages", err)
}

func (s *Service) removeFiles(ctx context.Context, engine Engine) error {
	key, list, preferences := engine.aptFiles()
	var failures []error
	for _, path := range append([]string{key, list, preferences}, engine.data...) {
		failures = append(failures, os.RemoveAll(s.path(path)))
	}
	if err := errors.Join(failures...); err != nil {
		return fmt.Errorf("remove the files of %s: %w", engine.Name, err)
	}
	return s.config.Store.DeleteDatabaseEngine(ctx, engine.ID)
}

func fetchKey(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %s", response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, maxKeySize))
}
