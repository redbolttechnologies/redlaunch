// Package update replaces the panel's own program and rolls back when the new
// version does not start.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/github"
	"redlaunch/internal/native/install"
	"redlaunch/internal/native/system"
)

const (
	manifestName  = "redlaunch-native-release.json"
	contract      = 1
	maxBinarySize = 200 << 20

	checkTimeout    = 30 * time.Second
	downloadTimeout = 15 * time.Minute
)

// Phases of an update after its program was downloaded. The state file
// survives the panel's restart.
const (
	phasePrepared   = "prepared"
	phaseSwitching  = "switching"
	phaseComplete   = "complete"
	phaseRolledBack = "rolled_back"
	phaseFailed     = "failed"
)

var (
	// ErrRunning means an update has not finished yet.
	ErrRunning = errors.New("an update is already running")
	// ErrDevelopmentBuild means the running program is not a release.
	ErrDevelopmentBuild = errors.New("development builds cannot be updated")
	// ErrReleaseChanged means another release was published after the check.
	ErrReleaseChanged = errors.New("a different release was published in the meantime; check for updates again")
)

// Releases reads published releases.
type Releases interface {
	LatestWithManifest(ctx context.Context, manifestName string) (github.Release, error)
	Download(ctx context.Context, asset application.ReleaseAsset, destination, expectedSHA256 string, maxBytes int64) error
}

// Config contains the service dependencies.
type Config struct {
	Releases Releases
	Runner   system.Runner
	// Version and Architecture describe the running program.
	Version      string
	Architecture string
	// StateDirectory contains the panel database.
	StateDirectory string
	// Snapshot copies the closed panel database to a new file.
	Snapshot func(ctx context.Context, destination string) error
	// Healthy blocks until the restarted panel works, or returns an error.
	Healthy func(ctx context.Context) error
	// BinaryDirectory replaces the installation directory, for tests.
	BinaryDirectory string
}

// Service checks for, downloads, and applies panel updates.
type Service struct {
	config Config

	mu          sync.Mutex
	downloading bool
	target      string
	err         error
}

// Status is the result of a release check.
type Status struct {
	Latest    string
	URL       string
	Available bool
}

// Progress describes the running or last update.
type Progress struct {
	// State is "running", "complete", "rolled_back", or "failed".
	State string
	// Downloaded is true once the new program is ready to be started.
	Downloaded bool
	From, To   string
	Reason     string
}

type state struct {
	Phase  string `json:"phase"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason,omitempty"`
}

type manifest struct {
	Version  string `json:"version"`
	Contract int    `json:"contract"`
	Binaries map[string]struct {
		Asset  string `json:"asset"`
		SHA256 string `json:"sha256"`
	} `json:"binaries"`
}

// New creates the update service.
func New(config Config) (*Service, error) {
	if config.Runner == nil || config.StateDirectory == "" {
		return nil, errors.New("update service requires a command runner and the state directory")
	}
	if config.BinaryDirectory == "" {
		config.BinaryDirectory = install.BinaryDirectory
	}
	return &Service{config: config}, nil
}

// Check reads the latest release.
func (s *Service) Check(ctx context.Context) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	release, _, _, err := s.latest(ctx)
	if err != nil {
		return Status{}, err
	}
	order, err := application.CompareReleaseVersions(s.config.Version, release.Version)
	if err != nil {
		return Status{}, ErrDevelopmentBuild
	}
	return Status{Latest: release.Version, URL: release.HTMLURL, Available: order < 0}, nil
}

// latest returns the newest release and its program for this architecture.
func (s *Service) latest(ctx context.Context) (github.Release, application.ReleaseAsset, string, error) {
	fail := func(err error) (github.Release, application.ReleaseAsset, string, error) {
		return github.Release{}, application.ReleaseAsset{}, "", err
	}
	if _, err := application.ParseReleaseVersion(s.config.Version); err != nil {
		return fail(ErrDevelopmentBuild)
	}
	release, err := s.config.Releases.LatestWithManifest(ctx, manifestName)
	if err != nil {
		return fail(err)
	}
	var contents manifest
	if err := json.Unmarshal(release.Manifest, &contents); err != nil || contents.Version != release.Version {
		return fail(application.ErrReleaseUnavailable)
	}
	if contents.Contract != contract {
		return fail(application.ErrReleaseIncompatible)
	}
	binary, ok := contents.Binaries[s.config.Architecture]
	if !ok {
		return fail(application.ErrReleaseIncompatible)
	}
	asset, checksum, ok := release.Asset(binary.Asset)
	if !ok || !strings.EqualFold(checksum, binary.SHA256) {
		return fail(application.ErrReleaseUnavailable)
	}
	return release, asset, checksum, nil
}

// Start downloads the given version in the background and then hands over to
// the update unit, because the panel cannot supervise its own restart.
func (s *Service) Start(version string) error {
	order, err := application.CompareReleaseVersions(s.config.Version, version)
	if err != nil {
		return ErrDevelopmentBuild
	}
	if order >= 0 {
		return application.ErrReleaseIncompatible
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.downloading || s.pending() {
		return ErrRunning
	}
	s.downloading, s.target, s.err = true, version, nil
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), downloadTimeout)
		defer cancel()
		err := s.prepare(ctx, version)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.downloading, s.err = false, err
	}()
	return nil
}

func (s *Service) prepare(ctx context.Context, version string) error {
	release, asset, checksum, err := s.latest(ctx)
	if err != nil {
		return err
	}
	if release.Version != version {
		return ErrReleaseChanged
	}
	candidate := s.candidate()
	if err := s.config.Releases.Download(ctx, asset, candidate, checksum, maxBinarySize); err != nil {
		return fmt.Errorf("download %s: %w", asset.Name, err)
	}
	if err := os.Chmod(candidate, 0o755); err != nil {
		return err
	}
	// A program that cannot even start on this server never replaces the
	// current one.
	output, err := s.config.Runner.Run(ctx, candidate, "version")
	if err != nil {
		return fmt.Errorf("start the downloaded program: %w", err)
	}
	if !strings.HasPrefix(output, install.BinaryName+" "+version+" ") {
		return errors.New("the downloaded program reports a different version")
	}
	if err := copyFile(s.binary(install.BinaryName), s.binary(install.PreviousName), 0o755); err != nil {
		return fmt.Errorf("keep the current program: %w", err)
	}
	if err := s.save(state{Phase: phasePrepared, From: s.config.Version, To: version}); err != nil {
		return err
	}
	if err := system.WriteFile(s.binary(install.PendingName), "", 0o600); err != nil {
		return err
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "start", "--no-block", install.UpdateUnit); err != nil {
		return errors.Join(fmt.Errorf("start the update: %w", err), os.Remove(s.binary(install.PendingName)), os.Remove(s.statePath()))
	}
	return nil
}

// Progress returns the running or last update.
func (s *Service) Progress() (Progress, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.downloading {
		return Progress{State: "running", From: s.config.Version, To: s.target}, true, nil
	}
	if s.err != nil {
		return Progress{State: "failed", From: s.config.Version, To: s.target, Reason: s.err.Error()}, true, nil
	}
	saved, err := s.load()
	if errors.Is(err, os.ErrNotExist) {
		return Progress{}, false, nil
	}
	if err != nil {
		return Progress{}, false, err
	}
	progress := Progress{State: saved.Phase, Downloaded: true, From: saved.From, To: saved.To, Reason: saved.Reason}
	if saved.Phase == phasePrepared || saved.Phase == phaseSwitching {
		progress.State = "running"
	}
	return progress, true, nil
}

// Apply runs in the update unit, using the previous program. It switches to the
// downloaded program and restores the previous one when the panel does not
// become healthy. When ctx ends, for example because the server shuts down, the
// update stays pending and the next boot continues it.
func (s *Service) Apply(ctx context.Context) error {
	if !s.pending() {
		return nil
	}
	current, err := s.load()
	if err != nil {
		return err
	}
	switch current.Phase {
	case phasePrepared:
		err = s.switchVersion(ctx, &current)
	case phaseSwitching:
		err = errors.New("the update was interrupted")
	default:
		return os.Remove(s.binary(install.PendingName))
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		current.Phase = phaseComplete
		return s.finish(current)
	}
	current.Reason = err.Error()
	if current.Phase == phasePrepared {
		// Nothing was replaced yet.
		current.Phase = phaseRolledBack
		if startErr := s.start(ctx); startErr != nil {
			current.Phase = phaseFailed
			current.Reason = errors.Join(err, startErr).Error()
		}
	} else if rollbackErr := s.rollBack(ctx); rollbackErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		current.Phase = phaseFailed
		current.Reason = errors.Join(err, rollbackErr).Error()
	} else {
		current.Phase = phaseRolledBack
	}
	return errors.Join(err, s.finish(current))
}

func (s *Service) switchVersion(ctx context.Context, current *state) error {
	if err := s.stop(ctx); err != nil {
		return err
	}
	if err := os.Remove(s.snapshot()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.config.Snapshot(ctx, s.snapshot()); err != nil {
		return fmt.Errorf("copy the panel database: %w", err)
	}
	// From here on, an interruption leads to a rollback.
	switching := *current
	switching.Phase = phaseSwitching
	if err := s.save(switching); err != nil {
		return err
	}
	*current = switching
	if err := os.Rename(s.candidate(), s.binary(install.BinaryName)); err != nil {
		return fmt.Errorf("install the new program: %w", err)
	}
	return s.start(ctx)
}

func (s *Service) rollBack(ctx context.Context) error {
	if err := s.stop(ctx); err != nil {
		return err
	}
	if err := copyFile(s.binary(install.PreviousName), s.binary(install.BinaryName), 0o755); err != nil {
		return fmt.Errorf("restore the previous program: %w", err)
	}
	database := filepath.Join(s.config.StateDirectory, "panel.db")
	// The new version's write-ahead log must not be applied to the old data.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(database + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("restore the panel database: %w", err)
		}
	}
	if err := copyFile(s.snapshot(), database, 0o600); err != nil {
		return fmt.Errorf("restore the panel database: %w", err)
	}
	return s.start(ctx)
}

func (s *Service) stop(ctx context.Context) error {
	if _, err := s.config.Runner.Run(ctx, "systemctl", "stop", install.PanelUnit); err != nil {
		return fmt.Errorf("stop the panel: %w", err)
	}
	return nil
}

// start refreshes the units from the installed program and starts the panel.
func (s *Service) start(ctx context.Context) error {
	if _, err := s.config.Runner.Run(ctx, s.binary(install.BinaryName), "write-units"); err != nil {
		return fmt.Errorf("write the panel's units: %w", err)
	}
	// Earlier failed starts must not count against this one.
	_, _ = s.config.Runner.Run(ctx, "systemctl", "reset-failed", install.PanelUnit)
	if _, err := s.config.Runner.Run(ctx, "systemctl", "start", install.PanelUnit); err != nil {
		return fmt.Errorf("start the panel: %w", err)
	}
	if err := s.config.Healthy(ctx); err != nil {
		return fmt.Errorf("check the panel: %w", err)
	}
	return nil
}

func (s *Service) finish(result state) error {
	if err := s.save(result); err != nil {
		return err
	}
	_ = os.Remove(s.candidate())
	return os.Remove(s.binary(install.PendingName))
}

func (s *Service) pending() bool {
	_, err := os.Lstat(s.binary(install.PendingName))
	return err == nil
}

func (s *Service) load() (state, error) {
	contents, err := os.ReadFile(s.statePath())
	if err != nil {
		return state{}, fmt.Errorf("read update state: %w", err)
	}
	var result state
	if err := json.Unmarshal(contents, &result); err != nil {
		return state{}, fmt.Errorf("read update state: %w", err)
	}
	return result, nil
}

func (s *Service) save(value state) error {
	contents, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := system.WriteFile(s.statePath(), string(contents), 0o600); err != nil {
		return fmt.Errorf("save update state: %w", err)
	}
	return nil
}

func (s *Service) binary(name string) string { return filepath.Join(s.config.BinaryDirectory, name) }
func (s *Service) candidate() string         { return s.binary(install.BinaryName + ".new") }
func (s *Service) statePath() string         { return filepath.Join(s.config.StateDirectory, "update.json") }
func (s *Service) snapshot() string {
	return filepath.Join(s.config.StateDirectory, "panel.db.before-update")
}

func copyFile(source, destination string, mode os.FileMode) error {
	contents, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return system.WriteFile(destination, string(contents), mode)
}
