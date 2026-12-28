package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"redlaunch/internal/native/system"
)

// Stage is one visible installation step.
type Stage struct {
	Label string
	// State is "remaining", "active", "complete", or "failed".
	State string
}

// Progress is a snapshot of the installation.
type Progress struct {
	// State is "running", "complete", or "failed".
	State  string
	Stages []Stage
	Err    error
}

var stageLabels = []string{
	"Check the server",
	"Add the Caddy package repository",
	"Install Caddy",
	"Apply the configuration",
}

// Progress returns the current or last installation of this process.
func (s *Service) Progress() (Progress, bool) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if s.job == nil {
		return Progress{}, false
	}
	snapshot := *s.job
	snapshot.Stages = append([]Stage(nil), s.job.Stages...)
	return snapshot, true
}

// StartInstall installs Caddy in the background. The installation continues
// when the browser disconnects.
func (s *Service) StartInstall(ctx context.Context, domain string) error {
	domain, err := ValidateDomain(domain)
	if err != nil {
		return err
	}
	installed, err := s.Installed(ctx)
	if err != nil {
		return err
	}
	if installed {
		return ErrAlreadyInstalled
	}
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if s.job != nil && s.job.State == "running" {
		return ErrInstallRunning
	}
	job := &Progress{State: "running"}
	for _, label := range stageLabels {
		job.Stages = append(job.Stages, Stage{Label: label, State: "remaining"})
	}
	done := make(chan struct{})
	s.job, s.done = job, done
	go func() {
		defer close(done)
		installCtx, cancel := context.WithTimeout(context.Background(), installTimeout)
		defer cancel()
		s.runInstall(installCtx, job, domain)
	}()
	return nil
}

// Wait blocks until a running installation ends, so a panel restart does not
// interrupt the package manager.
func (s *Service) Wait(ctx context.Context) error {
	s.jobMu.Lock()
	done := s.done
	s.jobMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) runInstall(ctx context.Context, job *Progress, domain string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	steps := []func(context.Context) error{
		s.checkServer,
		s.addRepository,
		s.installPackage,
		func(ctx context.Context) error { return s.configure(ctx, domain) },
	}
	for i, step := range steps {
		s.updateJob(func() { job.Stages[i].State = "active" })
		if err := step(ctx); err != nil {
			s.updateJob(func() {
				job.Stages[i].State = "failed"
				job.State, job.Err = "failed", err
			})
			return
		}
		s.updateJob(func() { job.Stages[i].State = "complete" })
	}
	s.updateJob(func() { job.State = "complete" })
}

func (s *Service) updateJob(update func()) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	update()
}

// checkServer refuses an existing Caddy or a busy port. A previous attempt of
// the panel itself is recorded as "installing" and may be repeated.
func (s *Service) checkServer(ctx context.Context) error {
	state, err := s.config.Store.ComponentState(ctx, component)
	if err != nil {
		return err
	}
	exists := s.caddyExists(ctx)
	if exists && state != stateInstalling {
		return ErrAlreadyInstalled
	}
	if !exists {
		for _, port := range []string{"80", "443"} {
			if err := s.config.PortFree(port); err != nil {
				return fmt.Errorf("%w: %s", ErrPortInUse, port)
			}
		}
	}
	return s.config.Store.SetComponentState(ctx, component, stateInstalling)
}

func (s *Service) caddyExists(ctx context.Context) bool {
	for _, path := range []string{"usr/bin/caddy", "usr/local/bin/caddy", "etc/caddy/Caddyfile"} {
		if _, err := os.Lstat(s.path(path)); err == nil {
			return true
		}
	}
	status, err := s.config.Runner.Run(ctx, "dpkg-query", "-W", "-f=${db:Status-Status}", "caddy")
	return err == nil && strings.TrimSpace(status) == "installed"
}

func (s *Service) addRepository(ctx context.Context) error {
	key, err := s.config.FetchKey(ctx)
	if err != nil {
		return fmt.Errorf("download the Caddy signing key: %w", err)
	}
	if !bytes.HasPrefix(key, []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----")) {
		return errors.New("download the Caddy signing key: unexpected response")
	}
	for path, contents := range map[string]string{
		"etc/apt/keyrings/redlaunch-caddy.asc":        string(key),
		"etc/apt/sources.list.d/redlaunch-caddy.list": aptSource,
		"etc/apt/preferences.d/redlaunch-caddy":       aptPreferences,
	} {
		if err := system.WriteFile(s.path(path), contents, 0o644); err != nil {
			return fmt.Errorf("configure the Caddy repository: %w", err)
		}
	}
	// By default apt reports success when a repository cannot be used.
	if _, err := s.config.Runner.Run(ctx, "apt-get", "-o", "DPkg::Lock::Timeout=120", "-o", "APT::Update::Error-Mode=any", "update"); err != nil {
		return fmt.Errorf("update the package lists: %w", err)
	}
	return nil
}

func (s *Service) installPackage(ctx context.Context) error {
	if _, err := s.config.Runner.Run(ctx, "apt-get", "-o", "DPkg::Lock::Timeout=120", "-o", "Dpkg::Options::=--force-confold",
		"install", "-y", "--no-install-recommends", "caddy"); err != nil {
		return fmt.Errorf("install Caddy: %w", err)
	}
	return nil
}

func (s *Service) configure(ctx context.Context, domain string) error {
	if err := system.WriteFile(s.path("etc/systemd/system/caddy.service.d/redlaunch.conf"), serviceDropIn, 0o644); err != nil {
		return fmt.Errorf("configure the Caddy service: %w", err)
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd: %w", err)
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "enable", "caddy.service"); err != nil {
		return fmt.Errorf("enable Caddy: %w", err)
	}
	// The admin address changes, so a reload could not reach the running Caddy.
	if _, err := s.apply(ctx, domain, "restart"); err != nil {
		return err
	}
	if err := s.config.Store.SetPanelDomain(ctx, domain); err != nil {
		return err
	}
	return s.config.Store.SetComponentState(ctx, component, stateInstalled)
}
