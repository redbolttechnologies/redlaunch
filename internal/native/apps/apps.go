// Package apps runs applications as systemd services or static sites, each with
// its own Linux user.
package apps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
	"redlaunch/internal/sshkeys"
)

// The application types.
const (
	TypeService = "service"
	TypeStatic  = "static"
)

const (
	firstPort = 20000
	lastPort  = 29999

	changeTimeout = 80 * time.Second
	// settleTime is how long a service must run before it counts as started.
	settleTime = 2 * time.Second
)

// ErrStopped means a service ended right after it was started.
var ErrStopped = errors.New("the application stopped right after it was started")

// InputError explains to the user why a value was not accepted.
type InputError struct{ Message string }

func (e *InputError) Error() string { return e.Message }

// Store persists the applications.
type Store interface {
	Applications(context.Context) ([]store.Application, error)
	Application(ctx context.Context, name string) (store.Application, error)
	CreateApplication(context.Context, store.Application) (store.Application, error)
	UpdateApplication(context.Context, store.Application) error
	TouchApplication(ctx context.Context, id int64) error
	DeleteApplication(ctx context.Context, id int64) error
	RuntimeLines(context.Context) ([]store.RuntimeLine, error)
	SSHKeys(ctx context.Context, applicationID int64) ([]store.SSHKey, error)
	CreateSSHKey(context.Context, store.SSHKey) (store.SSHKey, error)
	DeleteSSHKey(ctx context.Context, applicationID, id int64) error
}

// Runner executes commands. Copy writes the output while the command runs.
type Runner interface {
	system.Runner
	Copy(ctx context.Context, output io.Writer, name string, args ...string) error
}

// Proxy publishes the applications.
type Proxy interface {
	RemoveApplication(ctx context.Context, id int64) error
}

// Config contains the service dependencies. Empty optional fields use the
// server's real files and network.
type Config struct {
	Store  Store
	Runner Runner
	Proxy  Proxy
	// Keys creates SSH keys. The default uses ssh-keygen.
	Keys sshkeys.Generator
	// Root prefixes every file path, for tests.
	Root     string
	Chown    func(path string, uid, gid int) error
	PortFree func(port string) error
}

// Service manages the applications.
type Service struct {
	config Config
	settle time.Duration

	// changes serializes everything that modifies an application.
	changes sync.Mutex

	sandboxLock sync.Mutex
	sandbox     *Sandbox

	limits archiveLimits
	free   func(path string) (uint64, error)

	// deployLock protects the names of the applications that are being
	// deployed, and of the directories that belong to running uploads.
	deployLock sync.Mutex
	deploying  map[string]bool
	uploads    map[string]bool
}

// New creates the application service.
func New(config Config) (*Service, error) {
	if config.Store == nil || config.Runner == nil || config.Proxy == nil {
		return nil, errors.New("application service requires a store, a command runner, and a proxy")
	}
	if config.Keys == nil {
		config.Keys = sshkeys.CommandGenerator{}
	}
	if config.Chown == nil {
		config.Chown = os.Lchown
	}
	if config.PortFree == nil {
		config.PortFree = system.PortFree
	}
	return &Service{config: config, settle: settleTime, limits: defaultLimits, free: freeSpace,
		deploying: map[string]bool{}, uploads: map[string]bool{}}, nil
}

// Input contains the settings of an application.
type Input struct {
	Command string
	// Runtime and Line select an installed runtime version, or are empty.
	Runtime, Line string
	// Fallback serves index.html of a static site for unknown paths.
	Fallback bool
}

// Overview is an application with its current state.
type Overview struct {
	store.Application
	// State is "running", "starting", "restarting", "failed", or "stopped".
	// Static sites have no state of their own.
	State string
	// NeedsRestart means the running service predates a change of its settings,
	// environment, or runtime.
	NeedsRestart bool
}

// User returns the Linux user of the application.
func (o Overview) User() string { return UserName(o.Name) }

// Directory returns the application's directory.
func (o Overview) Directory() string { return directory(o.Name) }

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

func validateName(name string) (string, error) {
	name = strings.TrimSpace(name)
	// Linux limits user names to 32 characters.
	if len(name) > 32-len(userPrefix) || !namePattern.MatchString(name) {
		return "", &InputError{Message: fmt.Sprintf("Use a name of up to %d lowercase letters, digits, and single hyphens that starts with a letter.", 32-len(userPrefix))}
	}
	return name, nil
}

// apply validates the settings and copies them to the application.
func (s *Service) apply(ctx context.Context, a *store.Application, input Input) error {
	a.Command, a.Runtime, a.Line, a.Fallback = "", "", "", false
	if a.Type == TypeStatic {
		a.Fallback = input.Fallback
		return nil
	}
	a.Command = strings.TrimSpace(input.Command)
	if input.Runtime != "" || input.Line != "" {
		lines, err := s.config.Store.RuntimeLines(ctx)
		if err != nil {
			return err
		}
		for _, line := range lines {
			if line.Runtime == input.Runtime && line.Line == input.Line {
				a.Runtime, a.Line = line.Runtime, line.Line
			}
		}
		if a.Runtime == "" {
			return &InputError{Message: "Select an installed runtime version."}
		}
	}
	_, err := s.renderUnit(*a, nil)
	return err
}

// Create adds an application. A service is not started, because its files have
// not been uploaded yet.
func (s *Service) Create(ctx context.Context, name, kind string, input Input) (store.Application, error) {
	name, err := validateName(name)
	if err != nil {
		return store.Application{}, err
	}
	if kind != TypeService && kind != TypeStatic {
		return store.Application{}, &InputError{Message: "Select an application type."}
	}
	ctx, done := s.change(ctx)
	defer done()
	a := store.Application{Name: name, Type: kind, Port: firstPort}
	if err := s.apply(ctx, &a, input); err != nil {
		return store.Application{}, err
	}
	existing, err := s.config.Store.Applications(ctx)
	if err != nil {
		return store.Application{}, err
	}
	ports := map[int]bool{}
	for _, other := range existing {
		ports[other.Port] = true
		if other.Name == name {
			return store.Application{}, &InputError{Message: "An application with this name already exists."}
		}
	}
	if _, found, err := s.findUser(UserName(name)); err != nil {
		return store.Application{}, err
	} else if found {
		return store.Application{}, &InputError{Message: fmt.Sprintf("The Linux user %s already exists on this server. Use another name.", UserName(name))}
	}
	if _, err := os.Lstat(s.path(directory(name))); err == nil {
		return store.Application{}, &InputError{Message: fmt.Sprintf("The directory %s already exists. Move or delete it, or use another name.", directory(name))}
	}
	for ports[a.Port] || s.config.PortFree(strconv.Itoa(a.Port)) != nil {
		if a.Port++; a.Port > lastPort {
			return store.Application{}, errors.New("no free port is left")
		}
	}
	if a, err = s.config.Store.CreateApplication(ctx, a); err != nil {
		return store.Application{}, err
	}
	if err := s.ensure(ctx, a); err != nil {
		return store.Application{}, errors.Join(err, s.remove(ctx, a, true))
	}
	return a, nil
}

// Update changes the settings. A running service keeps its old ones until it is
// restarted.
func (s *Service) Update(ctx context.Context, name string, input Input) error {
	ctx, done := s.change(ctx)
	defer done()
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return err
	}
	previous := a
	if err := s.apply(ctx, &a, input); err != nil {
		return err
	}
	if a == previous {
		return nil
	}
	if err := s.config.Store.UpdateApplication(ctx, a); err != nil {
		return err
	}
	if err := s.ensure(ctx, a); err != nil {
		return errors.Join(err, s.config.Store.UpdateApplication(ctx, previous), s.ensure(ctx, previous))
	}
	return nil
}

// ensure creates whatever is missing of an application's user, files, and unit.
func (s *Service) ensure(ctx context.Context, a store.Application) error {
	folder := directory(a.Name)
	user, err := s.ensureUser(ctx, UserName(a.Name), folder, "/bin/bash")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.path(Directory), 0o755); err != nil {
		return err
	}
	// The application owns only these two directories. It cannot replace its
	// environment files, because their directory belongs to root.
	base, uploads := fs.FileMode(0o750), fs.FileMode(0o750)
	if a.Type == TypeStatic {
		base, uploads = 0o751, 0o755
	}
	for _, item := range []struct {
		name string
		mode fs.FileMode
		uid  int
	}{{"", base, 0}, {"app", uploads, user.uid}, {"data", 0o750, user.uid}} {
		path := s.path(filepath.Join(folder, item.name))
		err := os.Mkdir(path, 0o700)
		if err == nil {
			err = os.Chmod(path, item.mode)
		} else if errors.Is(err, fs.ErrExist) {
			// An upload may have changed the mode.
			err = nil
		}
		if err := errors.Join(err, s.config.Chown(path, item.uid, user.gid)); err != nil {
			return err
		}
	}
	for _, name := range []string{variablesFile, secretsFile} {
		if _, err := os.Lstat(s.path(filepath.Join(folder, name))); errors.Is(err, fs.ErrNotExist) {
			if err := s.writePrivate(a.Name, name, "", user.gid); err != nil {
				return err
			}
		}
	}
	if err := s.writeAccess(ctx, a); err != nil {
		return err
	}
	if a.Type == TypeStatic {
		return s.syncStatic(ctx)
	}
	sandbox, err := s.Sandbox(ctx)
	if err != nil {
		return err
	}
	unit, err := s.renderUnit(a, sandbox.Options)
	if err != nil {
		return err
	}
	return s.writeUnit(ctx, unitName(a.Name), unit)
}

// Delete removes an application. Its files are deleted, or kept for root only.
func (s *Service) Delete(ctx context.Context, name string, deleteFiles bool) error {
	ctx, done := s.change(ctx)
	defer done()
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return err
	}
	return s.remove(ctx, a, deleteFiles)
}

func (s *Service) remove(ctx context.Context, a store.Application, deleteFiles bool) error {
	if err := s.config.Proxy.RemoveApplication(ctx, a.ID); err != nil {
		return fmt.Errorf("remove the routes: %w", err)
	}
	if a.Type == TypeService {
		if _, err := os.Lstat(s.path(filepath.Join(unitDirectory, unitName(a.Name)))); err == nil {
			if _, err := s.config.Runner.Run(ctx, "systemctl", "disable", "--now", "--quiet", unitName(a.Name)); err != nil {
				return fmt.Errorf("stop the application: %w", err)
			}
			if err := s.removeUnit(ctx, unitName(a.Name)); err != nil {
				return err
			}
			// A failed service stays listed until its state is reset.
			_, _ = s.config.Runner.Run(ctx, "systemctl", "reset-failed", unitName(a.Name))
		}
	}
	folder := s.path(directory(a.Name))
	// Nobody can sign in again while the user's processes are being ended.
	for _, name := range accessFiles {
		if err := os.RemoveAll(filepath.Join(folder, name)); err != nil {
			return fmt.Errorf("remove the SSH access: %w", err)
		}
	}
	if err := s.removeUser(ctx, UserName(a.Name)); err != nil {
		return err
	}
	if err := os.RemoveAll(s.path(activeDirectory(a.Name))); err != nil {
		return fmt.Errorf("delete an interrupted deployment: %w", err)
	}
	if deleteFiles {
		if err := os.RemoveAll(folder); err != nil {
			return fmt.Errorf("delete the files: %w", err)
		}
	} else if err := s.lockFiles(folder); err != nil {
		return fmt.Errorf("protect the kept files: %w", err)
	}
	if err := s.config.Store.DeleteApplication(ctx, a.ID); err != nil {
		return err
	}
	if a.Type == TypeStatic {
		return s.syncStatic(ctx)
	}
	return nil
}

// lockFiles gives kept files to root, so that a later user with the same ID
// cannot read them.
func (s *Service) lockFiles(folder string) error {
	if err := os.Chmod(folder, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(folder, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return s.config.Chown(path, 0, 0)
	})
}

// Restart starts a service, or restarts it when it is running. It also starts
// at boot from now on. Static sites need no restart.
func (s *Service) Restart(ctx context.Context, name string) error {
	ctx, done := s.change(ctx)
	defer done()
	a, err := s.config.Store.Application(ctx, name)
	if err != nil || a.Type == TypeStatic {
		return err
	}
	return s.start(ctx, a)
}

// start starts or restarts a service and checks that it keeps running.
func (s *Service) start(ctx context.Context, a store.Application) error {
	unit := unitName(a.Name)
	if _, err := s.config.Runner.Run(ctx, "systemctl", "enable", "--quiet", unit); err != nil {
		return fmt.Errorf("enable the application: %w", err)
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "restart", unit); err != nil {
		return errors.Join(ErrStopped, err)
	}
	// systemd reports success as soon as the program was started.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(s.settle):
	}
	states, err := s.states(ctx, []store.Application{a})
	if err != nil {
		return err
	}
	if states[a.Name].state != "running" {
		return ErrStopped
	}
	return nil
}

// Stop stops a service and keeps it stopped after a reboot.
func (s *Service) Stop(ctx context.Context, name string) error {
	ctx, done := s.change(ctx)
	defer done()
	a, err := s.config.Store.Application(ctx, name)
	if err != nil || a.Type == TypeStatic {
		return err
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "disable", "--now", "--quiet", unitName(a.Name)); err != nil {
		return fmt.Errorf("stop the application: %w", err)
	}
	return nil
}

// List returns every application with its state.
func (s *Service) List(ctx context.Context) ([]Overview, error) {
	applications, err := s.config.Store.Applications(ctx)
	if err != nil {
		return nil, err
	}
	return s.describe(ctx, applications)
}

// Get returns one application with its state.
func (s *Service) Get(ctx context.Context, name string) (Overview, error) {
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return Overview{}, err
	}
	described, err := s.describe(ctx, []store.Application{a})
	if err != nil {
		return Overview{}, err
	}
	return described[0], nil
}

func (s *Service) describe(ctx context.Context, applications []store.Application) ([]Overview, error) {
	states, err := s.states(ctx, applications)
	if err != nil {
		return nil, err
	}
	lines, err := s.config.Store.RuntimeLines(ctx)
	if err != nil {
		return nil, err
	}
	var result []Overview
	for _, a := range applications {
		overview := Overview{Application: a}
		if a.Type == TypeService {
			current := states[a.Name]
			changed := a.ChangedAt
			for _, line := range lines {
				if line.Runtime == a.Runtime && line.Line == a.Line && line.ChangedAt.After(changed) {
					changed = line.ChangedAt
				}
			}
			overview.State = current.state
			overview.NeedsRestart = current.state != "stopped" && changed.Unix() > current.startedAt
		}
		result = append(result, overview)
	}
	return result, nil
}

type unitState struct {
	state     string
	startedAt int64
}

func (s *Service) states(ctx context.Context, applications []store.Application) (map[string]unitState, error) {
	args := []string{"show", "--timestamp=unix", "--property=Id,ActiveState,SubState,ExecMainStartTimestamp"}
	units := len(args)
	for _, a := range applications {
		if a.Type == TypeService {
			args = append(args, unitName(a.Name))
		}
	}
	if len(args) == units {
		return nil, nil
	}
	output, err := s.config.Runner.Run(ctx, "systemctl", args...)
	if err != nil {
		return nil, fmt.Errorf("read the application states: %w", err)
	}
	result := map[string]unitState{}
	for block := range strings.SplitSeq(output, "\n\n") {
		values := map[string]string{}
		for line := range strings.SplitSeq(block, "\n") {
			key, value, _ := strings.Cut(line, "=")
			values[key] = strings.TrimSpace(value)
		}
		state := unitState{state: "stopped"}
		switch values["ActiveState"] {
		case "active", "reloading":
			state.state = "running"
		case "activating":
			state.state = "starting"
			if values["SubState"] == "auto-restart" {
				state.state = "restarting"
			}
		case "failed":
			state.state = "failed"
		}
		state.startedAt, _ = strconv.ParseInt(strings.TrimPrefix(values["ExecMainStartTimestamp"], "@"), 10, 64)
		name := strings.TrimSuffix(strings.TrimPrefix(values["Id"], unitPrefix), ".service")
		result[name] = state
	}
	return result, nil
}

// Recover makes the server match the database, for example after an interrupted
// change or a panel update. Running services are not restarted.
func (s *Service) Recover(ctx context.Context) error {
	s.changes.Lock()
	defer s.changes.Unlock()
	applications, err := s.config.Store.Applications(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, a := range applications {
		// This comes first, because the application's files can be missing.
		if err := s.recoverDeployment(ctx, a); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", a.Name, err))
			continue
		}
		if err := s.ensure(ctx, a); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", a.Name, err))
		}
	}
	return errors.Join(append(failures, s.removeUploads(applications))...)
}

// change starts an operation that a closed browser tab does not interrupt.
func (s *Service) change(ctx context.Context) (context.Context, func()) {
	return s.changeWithin(ctx, changeTimeout)
}

func (s *Service) changeWithin(ctx context.Context, timeout time.Duration) (context.Context, func()) {
	s.changes.Lock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	return ctx, func() {
		cancel()
		s.changes.Unlock()
	}
}

func (s *Service) path(name string) string {
	return filepath.Join("/", s.config.Root, name)
}
