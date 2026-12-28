package apps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"redlaunch/internal/native/install"
	"redlaunch/internal/native/system"
)

// requiredSandbox lists the options the installer checked on this server.
var requiredSandbox = []string{"ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes", "PrivateDevices=yes"}

// sandboxOption is an option that some hosts ignore or refuse.
type sandboxOption struct {
	directive string
	// effective reports from inside a service whether the option works.
	effective func() bool
}

func optionName(directive string) string {
	name, _, _ := strings.Cut(directive, "=")
	return name
}

// Sandbox describes the isolation this server supports.
type Sandbox struct {
	// Options are the directives written to the units.
	Options []string
	// Missing names the options that do not work on this server.
	Missing []string
}

const (
	probeUnit   = "redlaunch-native-probe.service"
	probeResult = "/run/redlaunch-native-probe"
	// ProbeCommand is the panel command that runs inside the probe service.
	ProbeCommand = "probe-sandbox"
)

// ProbeSandbox runs inside the probe service and prints the options that take
// effect there.
func ProbeSandbox(print func(string)) {
	for _, option := range optionalSandbox {
		if option.effective() {
			print(option.directive)
		}
	}
}

// Sandbox tests every option once and remembers the result.
func (s *Service) Sandbox(ctx context.Context) (Sandbox, error) {
	s.sandboxLock.Lock()
	defer s.sandboxLock.Unlock()
	if s.sandbox != nil {
		return *s.sandbox, nil
	}
	var all []string
	for _, option := range optionalSandbox {
		all = append(all, option.directive)
	}
	working, err := s.probe(ctx, all)
	if err != nil {
		if ctx.Err() != nil {
			return Sandbox{}, err
		}
		// At least one option keeps the service from starting.
		working = nil
		for _, directive := range all {
			if effective, err := s.probe(ctx, []string{directive}); err == nil {
				working = append(working, effective...)
			}
		}
		if _, err := s.probe(ctx, working); err != nil {
			return Sandbox{}, fmt.Errorf("start a sandboxed service: %w", err)
		}
	}
	result := Sandbox{Options: slices.Concat(requiredSandbox, working)}
	for _, directive := range all {
		if !slices.Contains(working, directive) {
			result.Missing = append(result.Missing, optionName(directive))
		}
	}
	s.sandbox = &result
	return result, nil
}

// probe starts a service with some options and returns those that take effect.
func (s *Service) probe(ctx context.Context, options []string) (working []string, err error) {
	unit := filepath.Join(unitDirectory, probeUnit)
	defer func() {
		err = errors.Join(err, os.RemoveAll(s.path(unit)), os.RemoveAll(s.path(unit+".d")), os.RemoveAll(s.path(probeResult)))
	}()
	contents := "[Service]\nType=oneshot\nUser=nobody\nExecStart=" + install.BinaryDirectory + "/" + install.BinaryName + " " + ProbeCommand +
		"\nStandardOutput=file:" + probeResult + "\nTimeoutStartSec=20\n" + strings.Join(slices.Concat(requiredSandbox, options), "\n") + "\n"
	if err := s.writeUnit(ctx, probeUnit, contents); err != nil {
		return nil, err
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "start", probeUnit); err != nil {
		_, _ = s.config.Runner.Run(ctx, "systemctl", "reset-failed", probeUnit)
		return nil, err
	}
	output, err := os.ReadFile(s.path(probeResult))
	if err != nil {
		return nil, fmt.Errorf("read sandbox test: %w", err)
	}
	lines := strings.Split(string(output), "\n")
	for _, directive := range options {
		if slices.Contains(lines, directive) {
			working = append(working, directive)
		}
	}
	return working, nil
}

// writeUnit installs a unit that LXC images cannot weaken, and reloads systemd
// when something changed.
func (s *Service) writeUnit(ctx context.Context, name, contents string) error {
	path := s.path(filepath.Join(unitDirectory, name))
	override := filepath.Join(path+".d", lxcOverride)
	current, _ := os.ReadFile(path)
	target, _ := os.Readlink(override)
	if string(current) == contents && target == os.DevNull {
		return nil
	}
	if target != os.DevNull {
		if err := errors.Join(os.RemoveAll(override), os.MkdirAll(path+".d", 0o755)); err != nil {
			return err
		}
		if err := os.Symlink(os.DevNull, override); err != nil {
			return err
		}
	}
	if err := system.WriteFile(path, contents, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return s.reloadSystemd(ctx)
}

func (s *Service) removeUnit(ctx context.Context, name string) error {
	path := s.path(filepath.Join(unitDirectory, name))
	if err := errors.Join(os.RemoveAll(path), os.RemoveAll(path+".d")); err != nil {
		return err
	}
	return s.reloadSystemd(ctx)
}

func (s *Service) reloadSystemd(ctx context.Context) error {
	if _, err := s.config.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd: %w", err)
	}
	return nil
}
