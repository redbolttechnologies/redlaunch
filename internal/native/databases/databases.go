// Package databases installs database engines and manages their databases,
// users, and backups.
package databases

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/dbengine"
	"redlaunch/internal/native/job"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

const adminTimeout = time.Minute

var (
	// ErrNotInstalled means the engine is not installed.
	ErrNotInstalled = errors.New("the database engine is not installed")
	// ErrNotRunning means the engine does not run.
	ErrNotRunning = errors.New("the database engine is not running")
	// ErrBusy means a backup, restore, or similar operation uses the engine.
	ErrBusy = errors.New("another operation uses this database engine")
	// ErrNameInvalid means a database or user name has unsupported characters.
	ErrNameInvalid = errors.New("the name can contain letters, digits, hyphens, and underscores, and starts with a letter")
	// ErrNameReserved means the engines use the name themselves.
	ErrNameReserved = errors.New("the name is reserved")
	// ErrUserUnmanaged means a user with the name exists in the engine, but was
	// not created by the panel.
	ErrUserUnmanaged = errors.New("the user exists but was not created by Redlaunch Native")
)

// Store persists engines, databases, users, and backup schedules.
type Store interface {
	DatabaseEngines(context.Context) ([]store.DatabaseEngine, error)
	SaveDatabaseEngine(context.Context, store.DatabaseEngine) error
	DeleteDatabaseEngine(ctx context.Context, provider string) error
	Databases(context.Context) ([]application.ManagedDatabase, error)
	Database(ctx context.Context, name string) (application.ManagedDatabase, error)
	DatabaseByID(ctx context.Context, id int64) (application.ManagedDatabase, error)
	CreateDatabase(ctx context.Context, database application.ManagedDatabase, newOwner bool) (application.ManagedDatabase, error)
	DeleteDatabase(ctx context.Context, id int64) error
	DatabaseUsers(context.Context) ([]application.ManagedDatabaseUserDetail, error)
	CreateDatabaseUser(ctx context.Context, username, provider string, databases []string) error
	SetDatabaseGrants(ctx context.Context, username string, databases []string) error
	DeleteDatabaseUser(ctx context.Context, username string) error
	BackupSchedules(context.Context) (map[int64]application.BackupSchedule, error)
	SaveBackupSchedule(context.Context, application.BackupSchedule) error
	SaveBackupResult(ctx context.Context, databaseID int64, at time.Time, status string, size int64) error
}

// Runner runs host commands.
type Runner interface {
	system.Runner
	Execute(context.Context, system.Command) error
}

// Config contains the service dependencies. Empty optional fields use the
// server's real paths and network.
type Config struct {
	Store  Store
	Runner Runner
	// Architecture is "amd64" or "arm64".
	Architecture string
	// StateDirectory contains the backups.
	StateDirectory string
	// Root prefixes every other file path, for tests.
	Root     string
	FetchKey func(ctx context.Context, url string) ([]byte, error)
	// PortFree returns an error when a TCP port cannot be used.
	PortFree func(port string) error
}

// Service manages the server's database engines.
type Service struct {
	config Config
	jobs   job.Runner
	// background ends when the panel stops.
	background context.Context
	// admin serializes changes to databases and users.
	admin sync.Mutex
	// packages serializes the package manager and release checks.
	packages sync.Mutex
	// readyInterval is the pause between connection attempts.
	readyInterval time.Duration
}

// New creates the service. Backups stop when ctx ends.
func New(ctx context.Context, config Config) (*Service, error) {
	if config.Store == nil || config.Runner == nil || config.Architecture == "" || config.StateDirectory == "" {
		return nil, errors.New("database service requires a store, a command runner, the architecture, and the state directory")
	}
	if config.FetchKey == nil {
		config.FetchKey = fetchKey
	}
	if config.PortFree == nil {
		config.PortFree = system.PortFree
	}
	return &Service{config: config, background: ctx, readyInterval: time.Second}, nil
}

// Progress returns the running or last long operation.
func (s *Service) Progress() (job.Progress, bool) { return s.jobs.Progress() }

// Wait blocks until a running operation ends, so a panel restart does not
// interrupt the package manager.
func (s *Service) Wait(ctx context.Context) error { return s.jobs.Wait(ctx) }

// Databases returns the managed databases by name.
func (s *Service) Databases(ctx context.Context) ([]application.ManagedDatabase, error) {
	return s.config.Store.Databases(ctx)
}

// Database returns one managed database.
func (s *Service) Database(ctx context.Context, name string) (application.ManagedDatabase, error) {
	return s.config.Store.Database(ctx, name)
}

// Users returns the managed users with the databases they were granted.
func (s *Service) Users(ctx context.Context) ([]application.ManagedDatabaseUserDetail, error) {
	return s.config.Store.DatabaseUsers(ctx)
}

// Credentials are shown once and never stored.
type Credentials struct {
	Username string
	Password string
	// URI is the connection string, when it is about one database.
	URI string
}

// Create creates a database. An owner that does not exist yet is created with a
// generated password, which is returned.
func (s *Service) Create(ctx context.Context, provider, name, owner string) (*Credentials, error) {
	input, err := application.ValidateManagedDatabaseCreateInput(application.ManagedDatabaseCreateInput{Provider: provider, Name: name, Owner: owner})
	if err != nil {
		return nil, err
	}
	if err := errors.Join(validateName(input.Name), validateName(input.Owner)); err != nil {
		return nil, err
	}
	var credentials *Credentials
	err = s.administer(ctx, input.Provider, func(ctx context.Context, engine Engine, run dbengine.SQL) error {
		if _, err := s.config.Store.Database(ctx, input.Name); !errors.Is(err, application.ErrManagedDatabaseNotFound) {
			if err == nil {
				err = application.ErrManagedDatabaseAlreadyExists
			}
			return err
		}
		known, err := s.user(ctx, input.Owner)
		if err != nil && !errors.Is(err, application.ErrManagedDatabaseUserNotFound) {
			return err
		}
		newOwner := err != nil
		if !newOwner && known.User.Provider != engine.ID {
			return application.ErrManagedDatabaseProviderMismatch
		}
		if newOwner {
			if err := s.requireUnusedLogin(ctx, engine, run, input.Owner); err != nil {
				return err
			}
			credentials = &Credentials{Username: input.Owner, Password: rand.Text()}
			credentials.URI = connectionURI(engine, *credentials, input.Name)
			if err := engine.driver.CreateOwner(ctx, run, input.Owner, credentials.Password); err != nil {
				return err
			}
		}
		created := false
		undo := func(err error) error {
			if created {
				err = errors.Join(err, engine.driver.DropDatabase(ctx, run, input.Name, []string{input.Owner}))
			}
			if newOwner {
				err = errors.Join(err, engine.driver.DropUser(ctx, run, input.Owner))
			}
			return err
		}
		if err := engine.driver.CreateDatabase(ctx, run, input.Name, input.Owner); err != nil {
			return undo(err)
		}
		created = true
		if err := engine.driver.RestrictDatabase(ctx, run, input.Name); err != nil {
			return undo(err)
		}
		if _, err := s.config.Store.CreateDatabase(ctx, application.ManagedDatabase{Name: input.Name, Owner: input.Owner, Provider: engine.ID}, newOwner); err != nil {
			return undo(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return credentials, nil
}

// Delete drops a database. Its backups are kept.
func (s *Service) Delete(ctx context.Context, name string) error {
	database, err := s.config.Store.Database(ctx, name)
	if err != nil {
		return err
	}
	release, err := s.lock(ctx, database.Provider, lockWait)
	if err != nil {
		return err
	}
	defer release()
	return s.administer(ctx, database.Provider, func(ctx context.Context, engine Engine, run dbengine.SQL) error {
		users, err := s.config.Store.DatabaseUsers(ctx)
		if err != nil {
			return err
		}
		grantees := []string{database.Owner}
		for _, user := range users {
			if user.User.Username != database.Owner && slices.Contains(user.Databases, database.Name) {
				grantees = append(grantees, user.User.Username)
			}
		}
		if err := s.removeTimer(ctx, database.ID); err != nil {
			return err
		}
		if err := engine.driver.DropDatabase(ctx, run, database.Name, grantees); err != nil {
			return errors.Join(err, s.restoreTimer(ctx, database.ID))
		}
		return s.config.Store.DeleteDatabase(ctx, database.ID)
	})
}

// CreateUser creates a user with a generated password.
func (s *Service) CreateUser(ctx context.Context, provider, username string, databases []string) (Credentials, error) {
	credentials := Credentials{Password: rand.Text()}
	input, err := application.ValidateManagedDatabaseUserInput(application.ManagedDatabaseUserInput{Provider: provider, Username: username, Password: credentials.Password, Databases: databases})
	if err != nil {
		return Credentials{}, err
	}
	if err := validateName(input.Username); err != nil {
		return Credentials{}, err
	}
	credentials.Username = input.Username
	err = s.administer(ctx, input.Provider, func(ctx context.Context, engine Engine, run dbengine.SQL) error {
		if _, err := s.user(ctx, input.Username); !errors.Is(err, application.ErrManagedDatabaseUserNotFound) {
			if err == nil {
				err = application.ErrManagedDatabaseUserAlreadyExists
			}
			return err
		}
		if err := s.requireDatabases(ctx, engine.ID, input.Databases); err != nil {
			return err
		}
		if err := s.requireUnusedLogin(ctx, engine, run, input.Username); err != nil {
			return err
		}
		// CreateOwner also withdraws the access that PostgreSQL gives every
		// new role to every database.
		if err := engine.driver.CreateOwner(ctx, run, input.Username, input.Password); err != nil {
			return err
		}
		undo := func(err error) error {
			for _, database := range input.Databases {
				err = errors.Join(err, engine.driver.Revoke(ctx, run, database, input.Username))
			}
			return errors.Join(err, engine.driver.DropUser(ctx, run, input.Username))
		}
		for _, database := range input.Databases {
			if err := engine.driver.Grant(ctx, run, database, input.Username); err != nil {
				return undo(err)
			}
		}
		if err := s.config.Store.CreateDatabaseUser(ctx, input.Username, engine.ID, input.Databases); err != nil {
			return undo(err)
		}
		return nil
	})
	if err != nil {
		return Credentials{}, err
	}
	return credentials, nil
}

// ResetPassword gives a user a new generated password.
func (s *Service) ResetPassword(ctx context.Context, username string) (Credentials, error) {
	user, err := s.user(ctx, username)
	if err != nil {
		return Credentials{}, err
	}
	credentials := Credentials{Username: user.User.Username, Password: rand.Text()}
	err = s.administer(ctx, user.User.Provider, func(ctx context.Context, engine Engine, run dbengine.SQL) error {
		return engine.driver.SetPassword(ctx, run, credentials.Username, credentials.Password)
	})
	if err != nil {
		return Credentials{}, err
	}
	return credentials, nil
}

// SetAccess replaces the databases a user can use. Databases the user owns are
// not affected.
func (s *Service) SetAccess(ctx context.Context, username string, databases []string) error {
	wanted, err := application.ValidateManagedDatabaseGrants(databases)
	if err != nil {
		return err
	}
	user, err := s.user(ctx, username)
	if err != nil {
		return err
	}
	return s.administer(ctx, user.User.Provider, func(ctx context.Context, engine Engine, run dbengine.SQL) error {
		// Another request may have changed the access in the meantime.
		user, err := s.user(ctx, username)
		if err != nil {
			return err
		}
		if err := s.requireDatabases(ctx, engine.ID, wanted); err != nil {
			return err
		}
		all, err := s.config.Store.Databases(ctx)
		if err != nil {
			return err
		}
		var saved []string
		for _, database := range all {
			has, wants := slices.Contains(user.Databases, database.Name), slices.Contains(wanted, database.Name)
			if database.Provider != engine.ID || database.Owner == username {
				continue
			}
			if wants && !has {
				err = engine.driver.Grant(ctx, run, database.Name, username)
			} else if has && !wants {
				err = engine.driver.Revoke(ctx, run, database.Name, username)
			}
			if err != nil {
				return err
			}
			if wants {
				saved = append(saved, database.Name)
			}
		}
		return s.config.Store.SetDatabaseGrants(ctx, username, saved)
	})
}

// DeleteUser removes a user that owns no database.
func (s *Service) DeleteUser(ctx context.Context, username string) error {
	user, err := s.user(ctx, username)
	if err != nil {
		return err
	}
	return s.administer(ctx, user.User.Provider, func(ctx context.Context, engine Engine, run dbengine.SQL) error {
		user, err := s.user(ctx, username)
		if err != nil {
			return err
		}
		databases, err := s.config.Store.Databases(ctx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(databases, func(d application.ManagedDatabase) bool { return d.Owner == username }) {
			return application.ErrManagedDatabaseUserOwnsDatabase
		}
		// PostgreSQL does not delete a role that still has access.
		for _, database := range user.Databases {
			if err := engine.driver.Revoke(ctx, run, database, username); err != nil {
				return err
			}
		}
		if err := engine.driver.DropUser(ctx, run, username); err != nil {
			for _, database := range user.Databases {
				err = errors.Join(err, engine.driver.Grant(ctx, run, database, username))
			}
			return err
		}
		return s.config.Store.DeleteDatabaseUser(ctx, username)
	})
}

// Connections returns the connection strings of the users that can use a
// database, the owner's first. PASSWORD stands for the password.
func (s *Service) Connections(ctx context.Context, name string) ([]application.ManagedDatabaseConnection, error) {
	database, err := s.config.Store.Database(ctx, name)
	if err != nil {
		return nil, err
	}
	engine, err := Find(database.Provider)
	if err != nil {
		return nil, err
	}
	users, err := s.config.Store.DatabaseUsers(ctx)
	if err != nil {
		return nil, err
	}
	names := []string{database.Owner}
	for _, user := range users {
		if user.User.Username != database.Owner && slices.Contains(user.Databases, database.Name) {
			names = append(names, user.User.Username)
		}
	}
	var connections []application.ManagedDatabaseConnection
	for _, username := range names {
		connections = append(connections, application.ManagedDatabaseConnection{Username: username, URI: engine.driver.ConnectionURI(loopback, username, database.Name)})
	}
	return connections, nil
}

func connectionURI(engine Engine, credentials Credentials, database string) string {
	// The password consists of letters and digits only.
	return strings.Replace(engine.driver.ConnectionURI(loopback, credentials.Username, database), ":PASSWORD@", ":"+credentials.Password+"@", 1)
}

// administer runs a change against a running engine. A closed browser tab does
// not interrupt it.
func (s *Service) administer(ctx context.Context, provider string, change func(context.Context, Engine, dbengine.SQL) error) error {
	s.admin.Lock()
	defer s.admin.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adminTimeout)
	defer cancel()
	engine, installed, err := s.installed(ctx, provider)
	if err != nil {
		return err
	}
	if !s.running(ctx, engine, installed.Major) {
		return ErrNotRunning
	}
	return change(ctx, engine, s.sql(engine, installed.Major))
}

func (s *Service) user(ctx context.Context, username string) (application.ManagedDatabaseUserDetail, error) {
	users, err := s.config.Store.DatabaseUsers(ctx)
	if err != nil {
		return application.ManagedDatabaseUserDetail{}, err
	}
	for _, user := range users {
		if user.User.Username == username {
			return user, nil
		}
	}
	return application.ManagedDatabaseUserDetail{}, application.ErrManagedDatabaseUserNotFound
}

// requireUnusedLogin keeps the panel from handing out logins that were created
// by hand.
func (s *Service) requireUnusedLogin(ctx context.Context, engine Engine, run dbengine.SQL, username string) error {
	exists, err := engine.driver.UserExists(ctx, run, username)
	if err != nil {
		return err
	}
	if exists {
		return ErrUserUnmanaged
	}
	return nil
}

func (s *Service) requireDatabases(ctx context.Context, provider string, names []string) error {
	databases, err := s.config.Store.Databases(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !slices.ContainsFunc(databases, func(d application.ManagedDatabase) bool { return d.Name == name && d.Provider == provider }) {
			return application.ErrManagedDatabaseNotFound
		}
	}
	return nil
}

// Names are also used in backup paths and addresses, so they are more limited
// than the engines require.
var namePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)

var reservedNames = []string{"postgres", "template0", "template1", "root", "mysql", "mariadb", "sys", "public", "none", "information_schema", "performance_schema"}

func validateName(name string) error {
	if !namePattern.MatchString(name) {
		return ErrNameInvalid
	}
	if lower := strings.ToLower(name); slices.Contains(reservedNames, lower) || strings.HasPrefix(lower, "pg_") || strings.HasPrefix(lower, "rlws_") {
		return ErrNameReserved
	}
	return nil
}

func (s *Service) path(name string) string {
	return filepath.Join("/", s.config.Root, name)
}

func wrap(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", action, err)
}
