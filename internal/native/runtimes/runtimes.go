// Package runtimes installs language runtimes side by side from their official
// archives.
package runtimes

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"redlaunch/internal/native/job"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

const (
	// Directory contains <runtime>/<line>/<version>. The link "current" in a
	// line's directory names the build in use.
	Directory   = "/opt/redlaunch-native/runtimes"
	commandPath = "/usr/local/bin"
	currentLink = "current"

	maxArchiveSize = 1 << 30
	installTimeout = 30 * time.Minute
	checkTimeout   = 45 * time.Second
	checkInterval  = 24 * time.Hour
	retryInterval  = time.Hour
	// endingSoon is how early the panel warns about the end of support.
	endingSoon = 90 * 24 * time.Hour
)

var (
	// ErrUnknown means the runtime or version line does not exist.
	ErrUnknown = errors.New("this runtime version is not available")
	// ErrNotInstalled means the version line is not installed.
	ErrNotInstalled = errors.New("this runtime version is not installed")
	// ErrUpToDate means the newest build is already in use.
	ErrUpToDate = errors.New("the newest build is already installed")
	// ErrNoPrevious means no earlier build was kept.
	ErrNoPrevious = errors.New("no previous build is available")
)

// InUseError means applications still need the version line.
type InUseError struct{ Applications []string }

func (e *InUseError) Error() string {
	return "this runtime version is used by " + strings.Join(e.Applications, ", ")
}

// CommandExistsError means a default command would replace a foreign file.
type CommandExistsError struct{ Path string }

func (e *CommandExistsError) Error() string {
	return e.Path + " already exists and was not created by Redlaunch Native"
}

// Runtime describes one supported runtime.
type Runtime struct {
	ID   string
	Name string
	// Source names where the archives come from.
	Source string

	// strip is the number of leading path components in the archive.
	strip int
	// commands maps command names to files inside a build.
	commands map[string]string
	// check runs the runtime once and prints its version.
	check []string
	env   []string
	// home names the variable that contains the build's directory.
	home string
}

// All lists the supported runtimes in display order.
var All = []Runtime{
	{ID: "bun", Name: "Bun", Source: "Bun releases on GitHub", strip: 1,
		commands: map[string]string{"bun": "bun", "bunx": "bun"},
		check:    []string{"bun", "--version"}},
	{ID: "dotnet", Name: ".NET SDK", Source: "Microsoft",
		commands: map[string]string{"dotnet": "dotnet"}, home: "DOTNET_ROOT",
		check: []string{"dotnet", "--version"},
		env:   []string{"DOTNET_CLI_HOME=/tmp", "DOTNET_NOLOGO=1", "DOTNET_CLI_TELEMETRY_OPTOUT=1"}},
	{ID: "jdk", Name: "JDK", Source: "Eclipse Temurin by Adoptium", strip: 1,
		commands: binaries("java", "javac", "jar", "javadoc", "jcmd", "jshell", "jstack", "keytool"), home: "JAVA_HOME",
		check: []string{"bin/java", "--version"}},
	{ID: "python", Name: "Python", Source: "python-build-standalone by Astral, because python.org has no Linux builds", strip: 1,
		commands: binaries("python", "python3", "pip", "pip3"),
		// These modules depend on bundled libraries.
		check: []string{"bin/python3", "-c", "import ssl, sqlite3, sys; print(sys.version)"}},
	{ID: "go", Name: "Go", Source: "go.dev", strip: 1,
		commands: binaries("go", "gofmt"),
		check:    []string{"bin/go", "version"}},
}

func binaries(names ...string) map[string]string {
	result := map[string]string{}
	for _, name := range names {
		result[name] = "bin/" + name
	}
	return result
}

func find(id string) (Runtime, error) {
	for _, runtime := range All {
		if runtime.ID == id {
			return runtime, nil
		}
	}
	return Runtime{}, ErrUnknown
}

// Store persists installed runtimes and release checks.
type Store interface {
	RuntimeLines(context.Context) ([]store.RuntimeLine, error)
	SaveRuntimeLine(context.Context, store.RuntimeLine) error
	DeleteRuntimeLine(ctx context.Context, runtime, line string) error
	SetDefaultRuntime(ctx context.Context, runtime, line string) error
	RuntimeCatalog(ctx context.Context, runtime string) (store.RuntimeCatalog, error)
	SaveRuntimeCatalog(context.Context, store.RuntimeCatalog) error
	// RuntimeApplications returns the applications that use a line.
	RuntimeApplications(ctx context.Context, runtime, line string) ([]string, error)
}

// Service manages the installed runtimes.
type Service struct {
	// background ends when the panel stops.
	background context.Context

	store   Store
	runner  system.Runner
	catalog catalog
	// root prefixes every file path, for tests.
	root string

	jobs job.Runner
	// changes is held while files of any runtime change.
	changes sync.Mutex
	checks  sync.Mutex
}

// New creates the service for this server's architecture ("amd64" or "arm64").
// Installations stop when ctx ends.
func New(ctx context.Context, database Store, runner system.Runner, architecture string) (*Service, error) {
	if database == nil || runner == nil {
		return nil, errors.New("runtime service requires a store and a command runner")
	}
	processor, _ := os.ReadFile("/proc/cpuinfo")
	return &Service{background: ctx, store: database, runner: runner, catalog: catalog{
		client: newClient(), architecture: architecture, avx2: strings.Contains(string(processor), " avx2 "),
	}}, nil
}

// Status describes a version line's support and updates.
type Status string

const (
	StatusCurrent    Status = "current"
	StatusUpdate     Status = "update"
	StatusEndingSoon Status = "ending"
	StatusEnded      Status = "ended"
)

// Installed is one installed version line.
type Installed struct {
	Line      string
	Version   string
	Previous  string
	Default   bool
	ChangedAt time.Time
	// Update is the newer build that can be installed, or empty.
	Update string
	// Support is current, ending, or ended.
	Support Status
	EndsOn  string
}

// Overview is everything the panel shows about one runtime.
type Overview struct {
	Runtime
	Installed []Installed
	// Available lists the lines that are not installed.
	Available []Line
	CheckedAt time.Time
	// CheckFailed means the last release check did not succeed.
	CheckFailed bool
}

// List returns every supported runtime.
func (s *Service) List(ctx context.Context) ([]Overview, error) {
	lines, err := s.store.RuntimeLines(ctx)
	if err != nil {
		return nil, err
	}
	var result []Overview
	for _, runtime := range All {
		saved, available, err := s.saved(ctx, runtime.ID)
		if err != nil {
			return nil, err
		}
		overview := Overview{Runtime: runtime, CheckedAt: saved.CheckedAt, CheckFailed: saved.Error != ""}
		installed := map[string]bool{}
		for _, line := range lines {
			if line.Runtime == runtime.ID {
				installed[line.Line] = true
				overview.Installed = append(overview.Installed, describe(line, available, time.Now()))
			}
		}
		for _, line := range available {
			if !installed[line.Name] {
				overview.Available = append(overview.Available, line)
			}
		}
		result = append(result, overview)
	}
	return result, nil
}

func describe(line store.RuntimeLine, available []Line, now time.Time) Installed {
	result := Installed{Line: line.Line, Version: line.Version, Previous: line.PreviousVersion,
		Default: line.Default, ChangedAt: line.ChangedAt, Support: StatusCurrent}
	if len(available) == 0 {
		// Nothing is known yet.
		return result
	}
	// Sources drop a line when it no longer gets fixes.
	result.Support = StatusEnded
	for _, candidate := range available {
		if candidate.Name != line.Line {
			continue
		}
		if compareVersions(candidate.Version, line.Version) > 0 {
			result.Update = candidate.Version
		}
		result.EndsOn = candidate.EndsOn
		result.Support = StatusCurrent
		if candidate.Ended {
			result.Support = StatusEnded
		} else if end, err := time.Parse(time.DateOnly, candidate.EndsOn); err == nil {
			if now.After(end.AddDate(0, 0, 1)) {
				result.Support = StatusEnded
			} else if now.Add(endingSoon).After(end) {
				result.Support = StatusEndingSoon
			}
		}
	}
	return result
}

func (s *Service) saved(ctx context.Context, runtime string) (store.RuntimeCatalog, []Line, error) {
	saved, err := s.store.RuntimeCatalog(ctx, runtime)
	if err != nil || saved.Lines == "" {
		return saved, nil, err
	}
	var lines []Line
	if err := json.Unmarshal([]byte(saved.Lines), &lines); err != nil {
		return saved, nil, fmt.Errorf("read runtime releases: %w", err)
	}
	return saved, lines, nil
}

// Check reads the current releases of every runtime. A failure keeps the
// previous result and is shown for that runtime only.
func (s *Service) Check(ctx context.Context) error {
	return s.check(ctx, func(store.RuntimeCatalog) bool { return true })
}

func (s *Service) check(ctx context.Context, due func(store.RuntimeCatalog) bool) error {
	s.checks.Lock()
	defer s.checks.Unlock()
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	failures := make([]error, len(All))
	var group sync.WaitGroup
	for i, runtime := range All {
		group.Go(func() {
			saved, err := s.store.RuntimeCatalog(ctx, runtime.ID)
			if err != nil || !due(saved) {
				failures[i] = err
				return
			}
			lines, err := s.catalog.lines(ctx, runtime.ID)
			saved.AttemptedAt, saved.Error = time.Now(), ""
			if err != nil {
				saved.Error = err.Error()
				failures[i] = fmt.Errorf("%s: %w", runtime.Name, err)
			} else {
				encoded, _ := json.Marshal(lines)
				saved.Lines, saved.CheckedAt = string(encoded), saved.AttemptedAt
			}
			// Record a timed out check as well.
			failures[i] = errors.Join(failures[i], s.store.SaveRuntimeCatalog(context.WithoutCancel(ctx), saved))
		})
	}
	group.Wait()
	return errors.Join(failures...)
}

// CheckDaily checks for releases once a day until ctx ends. Nothing is
// installed. Errors are passed to report.
func (s *Service) CheckDaily(ctx context.Context, report func(error)) {
	for {
		err := s.check(ctx, func(saved store.RuntimeCatalog) bool {
			return time.Since(saved.CheckedAt) >= checkInterval && time.Since(saved.AttemptedAt) >= retryInterval
		})
		if err != nil && ctx.Err() == nil {
			report(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Minute):
		}
	}
}

// Progress returns the running or last installation.
func (s *Service) Progress() (job.Progress, bool) { return s.jobs.Progress() }

// Wait blocks until a running installation has ended.
func (s *Service) Wait(ctx context.Context) error { return s.jobs.Wait(ctx) }

// Install installs the newest build of a line, or updates the installed one.
// The build it replaces is kept for a rollback.
func (s *Service) Install(ctx context.Context, id, name string) error {
	runtime, err := find(id)
	if err != nil {
		return err
	}
	_, available, err := s.saved(ctx, id)
	if err != nil {
		return err
	}
	var line Line
	for _, candidate := range available {
		if candidate.Name == name {
			line = candidate
		}
	}
	if line.Name == "" {
		return ErrUnknown
	}
	if err := line.validate(); err != nil {
		return err
	}
	installed, err := s.installed(ctx, id, name)
	if err != nil && !errors.Is(err, ErrNotInstalled) {
		return err
	}
	title := fmt.Sprintf("Installing %s %s", runtime.Name, line.Version)
	if err == nil {
		if compareVersions(line.Version, installed.Version) <= 0 {
			return ErrUpToDate
		}
		title = fmt.Sprintf("Updating %s to %s", runtime.Name, line.Version)
	}
	if !s.changes.TryLock() {
		return job.ErrRunning
	}
	i := &installation{service: s, runtime: runtime, line: line}
	steps := []job.Step{
		{Label: "Download and verify", Run: i.download},
		{Label: "Unpack", Run: i.unpack},
		{Label: "Check and activate", Run: i.activate},
	}
	if id == "dotnet" {
		steps = append([]job.Step{{Label: "Install required system packages", Run: s.installDotnetPackages}}, steps...)
	}
	if line.Version == installed.PreviousVersion {
		// The build was rolled back and is still there.
		steps = []job.Step{{Label: "Check and activate", Run: func(ctx context.Context) error { return s.swap(ctx, runtime, installed) }}}
	}
	if err := s.jobs.Start(s.background, title, installTimeout, steps); err != nil {
		s.changes.Unlock()
		return err
	}
	go func() {
		_ = s.jobs.Wait(context.Background())
		i.cleanUp()
		s.changes.Unlock()
	}()
	return nil
}

type installation struct {
	service *Service
	runtime Runtime
	line    Line
	// staging is a private directory on the same filesystem as the result.
	staging string
}

func (i *installation) download(ctx context.Context) error {
	base := i.service.path(Directory)
	if err := os.MkdirAll(base, 0o755); err != nil {
		return err
	}
	var err error
	if i.staging, err = os.MkdirTemp(base, ".install-"); err != nil {
		return err
	}
	body, err := i.service.catalog.open(ctx, i.line.URL)
	if err != nil {
		return err
	}
	defer body.Close()
	file, err := os.OpenFile(i.archive(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	var digest hash.Hash = sha256.New()
	if len(i.line.Checksum) == sha512.Size*2 {
		digest = sha512.New()
	}
	written, copyErr := io.Copy(io.MultiWriter(file, digest), io.LimitReader(body, maxArchiveSize+1))
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return err
	}
	if written > maxArchiveSize {
		return errors.New("the download is too large")
	}
	if hex.EncodeToString(digest.Sum(nil)) != i.line.Checksum {
		return errors.New("the download does not match the published checksum")
	}
	return nil
}

func (i *installation) archive() string {
	return filepath.Join(i.staging, archiveName(i.line.URL))
}

func (i *installation) unpack(ctx context.Context) error {
	target := filepath.Join(i.staging, "build")
	if err := os.Mkdir(target, 0o755); err != nil {
		return err
	}
	// Runtimes are world-readable, whatever the panel's file mode mask is.
	if err := os.Chmod(target, 0o755); err != nil {
		return err
	}
	return unpack(ctx, i.archive(), target, i.runtime.strip)
}

func (i *installation) activate(ctx context.Context) error {
	s, name := i.service, i.line.Name
	installed, err := s.installed(ctx, i.runtime.ID, name)
	if err != nil && !errors.Is(err, ErrNotInstalled) {
		return err
	}
	build := s.build(i.runtime.ID, name, i.line.Version)
	if err := os.MkdirAll(filepath.Dir(build), 0o755); err != nil {
		return err
	}
	// An interrupted attempt can leave files behind.
	if err := os.RemoveAll(build); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(i.staging, "build"), build); err != nil {
		return err
	}
	if err := s.verify(ctx, i.runtime, build, i.line.Version); err != nil {
		return errors.Join(err, os.RemoveAll(build))
	}
	obsolete := installed.PreviousVersion
	line := store.RuntimeLine{Runtime: i.runtime.ID, Line: name, Version: i.line.Version, Source: i.line.URL,
		PreviousVersion: installed.Version, PreviousSource: installed.Source}
	if err := s.use(ctx, line, installed.Version); err != nil {
		return errors.Join(err, os.RemoveAll(build))
	}
	if obsolete != "" && obsolete != line.Version && obsolete != line.PreviousVersion {
		return os.RemoveAll(s.build(i.runtime.ID, name, obsolete))
	}
	return nil
}

func (i *installation) cleanUp() {
	if i.staging != "" {
		_ = os.RemoveAll(i.staging)
	}
}

// verify runs the new build once as an unprivileged user.
func (s *Service) verify(ctx context.Context, runtime Runtime, build, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := []string{"-u", "nobody", "--", "env", "-i", "PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	args = append(args, runtime.env...)
	args = append(args, filepath.Join(build, runtime.check[0]))
	output, err := s.runner.Run(ctx, "runuser", append(args, runtime.check[1:]...)...)
	if err != nil {
		return fmt.Errorf("the new build does not run on this server: %w", err)
	}
	release, _, _ := strings.Cut(version, "+")
	if !strings.Contains(output, release) {
		return fmt.Errorf("the new build reports an unexpected version: %.100q", output)
	}
	return nil
}

// use switches a line to another build. The link is changed back when the
// database cannot record the change.
func (s *Service) use(ctx context.Context, line store.RuntimeLine, before string) error {
	if err := s.link(line.Runtime, line.Line, line.Version); err != nil {
		return err
	}
	if err := s.store.SaveRuntimeLine(ctx, line); err != nil {
		if before == "" {
			return errors.Join(err, os.Remove(s.build(line.Runtime, line.Line, currentLink)))
		}
		return errors.Join(err, s.link(line.Runtime, line.Line, before))
	}
	return nil
}

func (s *Service) link(runtime, line, version string) error {
	return replaceLink(version, s.build(runtime, line, currentLink))
}

// RollBack returns to the previous build of a line and keeps the current one,
// so the change can be reversed.
func (s *Service) RollBack(ctx context.Context, id, name string) error {
	return s.change(ctx, id, name, s.swap)
}

func (s *Service) swap(ctx context.Context, runtime Runtime, line store.RuntimeLine) error {
	if line.PreviousVersion == "" {
		return ErrNoPrevious
	}
	if err := s.verify(ctx, runtime, s.build(line.Runtime, line.Line, line.PreviousVersion), line.PreviousVersion); err != nil {
		return err
	}
	before := line.Version
	line.Version, line.PreviousVersion = line.PreviousVersion, line.Version
	line.Source, line.PreviousSource = line.PreviousSource, line.Source
	return s.use(ctx, line, before)
}

// SetDefault puts a line's commands on every user's PATH.
func (s *Service) SetDefault(ctx context.Context, id, name string) error {
	return s.change(ctx, id, name, func(ctx context.Context, runtime Runtime, line store.RuntimeLine) error {
		if err := s.checkCommands(runtime); err != nil {
			return err
		}
		if err := s.store.SetDefaultRuntime(ctx, id, name); err != nil {
			return err
		}
		return s.linkCommands(runtime, name)
	})
}

// ClearDefault removes a runtime's commands from the PATH.
func (s *Service) ClearDefault(ctx context.Context, id, name string) error {
	return s.change(ctx, id, name, func(ctx context.Context, runtime Runtime, line store.RuntimeLine) error {
		if !line.Default {
			return nil
		}
		if err := s.store.SetDefaultRuntime(ctx, id, ""); err != nil {
			return err
		}
		return s.unlinkCommands(runtime)
	})
}

// Remove deletes a version line with all its builds, unless an application uses
// it.
func (s *Service) Remove(ctx context.Context, id, name string) error {
	return s.change(ctx, id, name, func(ctx context.Context, runtime Runtime, line store.RuntimeLine) error {
		users, err := s.store.RuntimeApplications(ctx, id, name)
		if err != nil {
			return err
		}
		if len(users) > 0 {
			return &InUseError{Applications: users}
		}
		// The database also refuses to delete a line that is in use.
		if err := s.store.DeleteRuntimeLine(ctx, id, name); err != nil {
			return err
		}
		var linkErr error
		if line.Default {
			linkErr = s.unlinkCommands(runtime)
		}
		return errors.Join(linkErr, os.RemoveAll(filepath.Dir(s.build(id, name, currentLink))))
	})
}

// change runs a short operation on an installed line. A closed browser tab does
// not interrupt it.
func (s *Service) change(ctx context.Context, id, name string, operation func(context.Context, Runtime, store.RuntimeLine) error) error {
	runtime, err := find(id)
	if err != nil {
		return err
	}
	if !s.changes.TryLock() {
		return job.ErrRunning
	}
	defer s.changes.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	line, err := s.installed(ctx, id, name)
	if err != nil {
		return err
	}
	return operation(ctx, runtime, line)
}

func (s *Service) installed(ctx context.Context, id, name string) (store.RuntimeLine, error) {
	lines, err := s.store.RuntimeLines(ctx)
	if err != nil {
		return store.RuntimeLine{}, err
	}
	for _, line := range lines {
		if line.Runtime == id && line.Line == name {
			return line, nil
		}
	}
	return store.RuntimeLine{}, ErrNotInstalled
}

func (s *Service) checkCommands(runtime Runtime) error {
	for command := range runtime.commands {
		path := s.path(filepath.Join(commandPath, command))
		if _, err := os.Lstat(path); err == nil && !s.ownsLink(path) {
			return &CommandExistsError{Path: filepath.Join(commandPath, command)}
		}
	}
	return nil
}

func (s *Service) linkCommands(runtime Runtime, line string) error {
	for command, file := range runtime.commands {
		target := filepath.Join(Directory, runtime.ID, line, currentLink, file)
		if err := replaceLink(target, s.path(filepath.Join(commandPath, command))); err != nil {
			return fmt.Errorf("add %s to the path: %w", command, err)
		}
	}
	return nil
}

func (s *Service) unlinkCommands(runtime Runtime) error {
	var failures []error
	for command := range runtime.commands {
		if path := s.path(filepath.Join(commandPath, command)); s.ownsLink(path) {
			failures = append(failures, os.Remove(path))
		}
	}
	return errors.Join(failures...)
}

// ownsLink reports whether a command is a link into the runtimes directory.
func (s *Service) ownsLink(path string) bool {
	target, err := os.Readlink(path)
	return err == nil && strings.HasPrefix(target, Directory+"/")
}

var icuPackage = regexp.MustCompile(`(?m)^libicu([0-9]+)\b`)

// installDotnetPackages adds the system libraries .NET needs. The ICU package
// has a different name on every release.
func (s *Service) installDotnetPackages(ctx context.Context) error {
	// Interrupting the package manager can leave the server half configured.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	if _, err := s.runner.Run(ctx, "apt-get", "-o", "DPkg::Lock::Timeout=120", "update"); err != nil {
		return fmt.Errorf("update the package lists: %w", err)
	}
	output, err := s.runner.Run(ctx, "apt-cache", "search", "--names-only", "^libicu[0-9]+$")
	if err != nil {
		return fmt.Errorf("find the ICU package: %w", err)
	}
	icu := ""
	for _, match := range icuPackage.FindAllStringSubmatch(output, -1) {
		if icu == "" || compareVersions(match[1], icu) > 0 {
			icu = match[1]
		}
	}
	if icu == "" {
		return errors.New("the package sources contain no ICU library")
	}
	if _, err := s.runner.Run(ctx, "apt-get", "-o", "DPkg::Lock::Timeout=120", "install", "-y", "--no-install-recommends",
		"ca-certificates", "openssl", "tzdata", "libicu"+icu); err != nil {
		return fmt.Errorf("install the required packages: %w", err)
	}
	return nil
}

// Recover removes leftovers of interrupted operations and makes the files match
// the database. Call it once before serving requests.
func (s *Service) Recover(ctx context.Context) error {
	lines, err := s.store.RuntimeLines(ctx)
	if err != nil {
		return err
	}
	known := map[string]store.RuntimeLine{}
	for _, line := range lines {
		known[line.Runtime+"/"+line.Line] = line
	}
	base := s.path(Directory)
	leftovers, err := filepath.Glob(filepath.Join(base, ".install-*"))
	if err != nil {
		return err
	}
	directories, err := filepath.Glob(filepath.Join(base, "*", "*"))
	if err != nil {
		return err
	}
	var failures []error
	for _, path := range leftovers {
		failures = append(failures, os.RemoveAll(path))
	}
	for _, directory := range directories {
		name, _ := filepath.Rel(base, directory)
		line, exists := known[filepath.ToSlash(name)]
		if strings.HasPrefix(name, ".") {
			continue
		}
		if !exists {
			failures = append(failures, os.RemoveAll(directory))
			continue
		}
		if target, _ := os.Readlink(filepath.Join(directory, currentLink)); target != line.Version {
			failures = append(failures, s.link(line.Runtime, line.Line, line.Version))
		}
		if runtime, err := find(line.Runtime); err == nil && line.Default && s.checkCommands(runtime) == nil {
			failures = append(failures, s.linkCommands(runtime, line.Line))
		}
		builds, err := os.ReadDir(directory)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		for _, build := range builds {
			if name := build.Name(); name != currentLink && name != line.Version && name != line.PreviousVersion {
				failures = append(failures, os.RemoveAll(filepath.Join(directory, name)))
			}
		}
	}
	return errors.Join(failures...)
}

// build returns the directory of one build, or of the link to the current one.
func (s *Service) build(runtime, line, version string) string {
	return s.path(filepath.Join(Directory, runtime, line, version))
}

func (s *Service) path(name string) string {
	return filepath.Join("/", s.root, name)
}

// replaceLink points a symbolic link somewhere else without a moment in which
// it does not exist.
func replaceLink(target, path string) error {
	temporary := path + ".redlaunch-new"
	if err := os.Remove(temporary); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(target, temporary); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

// Commands returns the command names of a runtime and the files they run in the
// current build of a line.
func Commands(id, line string) map[string]string {
	runtime, err := find(id)
	if err != nil {
		return nil
	}
	result := map[string]string{}
	for command, file := range runtime.commands {
		result[command] = filepath.Join(Directory, id, line, currentLink, file)
	}
	return result
}

// Environment returns the variables programs need to find the current build of
// a line. The PATH ends with the system's directories.
func Environment(id, line string) []string {
	const systemPath = "/usr/local/bin:/usr/bin:/bin"
	runtime, err := find(id)
	if err != nil {
		return []string{"PATH=" + systemPath}
	}
	build := filepath.Join(Directory, id, line, currentLink)
	result := []string{"PATH=" + filepath.Dir(filepath.Join(build, runtime.check[0])) + ":" + systemPath}
	if runtime.home != "" {
		result = append(result, runtime.home+"="+build)
	}
	return result
}
