// Package proxy installs and configures Caddy as the server's reverse proxy.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/caddy"
	"redlaunch/internal/native/system"
)

const (
	component       = "caddy"
	stateInstalling = "installing"
	stateInstalled  = "installed"

	signingKeyURL     = "https://dl.cloudsmith.io/public/caddy/stable/gpg.key"
	maxSigningKeySize = 64 << 10

	installTimeout = 15 * time.Minute
	applyTimeout   = time.Minute
)

// Fixed package configuration. The pin keeps apt from silently installing the
// distribution's Caddy when the vendor repository is unavailable.
const (
	aptSource = "deb [signed-by=/etc/apt/keyrings/redlaunch-caddy.asc] https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version main\n"

	aptPreferences = `Package: caddy
Pin: origin "dl.cloudsmith.io"
Pin-Priority: 1001

Package: caddy
Pin: release *
Pin-Priority: -1
`

	// Caddy's default admin API accepts any local process on a TCP port, which
	// would let a managed application rewrite the server's routes. A socket in
	// a private directory limits it to the caddy user and root.
	globalOptions = `{
	admin unix//run/caddy/admin.sock
}

`
	serviceDropIn = `[Service]
RuntimeDirectory=caddy
RuntimeDirectoryMode=0700
`
)

var (
	// ErrAlreadyInstalled means Caddy exists but was not installed by the panel.
	ErrAlreadyInstalled = errors.New("Caddy is already installed on this server")
	// ErrPortInUse means another program occupies port 80 or 443.
	ErrPortInUse = errors.New("port is already in use")
	// ErrInstallRunning means an installation is already in progress.
	ErrInstallRunning = errors.New("the installation is already running")
	// ErrNotInstalled means the proxy has not been set up yet.
	ErrNotInstalled = errors.New("Caddy is not installed")
	// ErrDomainInvalid means the value cannot get a public certificate.
	ErrDomainInvalid = errors.New("enter a full domain name such as panel.example.com")
)

// Store persists the installation state and the panel's hostname.
type Store interface {
	ComponentState(ctx context.Context, name string) (string, error)
	SetComponentState(ctx context.Context, name, state string) error
	PanelDomain(ctx context.Context) (string, error)
	SetPanelDomain(ctx context.Context, name string) error
}

// Config contains the service dependencies. Empty optional fields use the
// server's real paths and network.
type Config struct {
	Store  Store
	Runner system.Runner
	// PanelAddress is the panel's loopback listen address.
	PanelAddress string
	// Root prefixes every file path, for tests.
	Root     string
	FetchKey func(context.Context) ([]byte, error)
	// PortFree returns an error when a TCP port cannot be used.
	PortFree func(port string) error
}

// Service manages the Caddy installation.
type Service struct {
	config Config

	// mu serializes changes to Caddy's configuration.
	mu sync.Mutex

	jobMu sync.Mutex
	job   *Progress
	done  chan struct{}
}

// New creates the proxy service.
func New(config Config) (*Service, error) {
	if config.Store == nil || config.Runner == nil || config.PanelAddress == "" {
		return nil, errors.New("proxy service requires a store, a command runner, and the panel address")
	}
	if config.Root == "" {
		config.Root = "/"
	}
	if config.FetchKey == nil {
		config.FetchKey = fetchSigningKey
	}
	if config.PortFree == nil {
		config.PortFree = portFree
	}
	return &Service{config: config}, nil
}

// Installed reports whether first-run setup has completed.
func (s *Service) Installed(ctx context.Context) (bool, error) {
	state, err := s.config.Store.ComponentState(ctx, component)
	return state == stateInstalled, err
}

// Domain returns the panel's hostname, or an empty string.
func (s *Service) Domain(ctx context.Context) (string, error) {
	return s.config.Store.PanelDomain(ctx)
}

// ValidateDomain normalizes an optional panel hostname.
func ValidateDomain(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	name, err := application.ValidateDomainName(value)
	if err != nil || !strings.Contains(name, ".") {
		return "", ErrDomainInvalid
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return "", ErrDomainInvalid
	}
	return name, nil
}

// SetDomain publishes the panel at a hostname. An empty name removes the
// public route and leaves only the SSH tunnel.
func (s *Service) SetDomain(ctx context.Context, value string) error {
	name, err := ValidateDomain(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	installed, err := s.Installed(ctx)
	if err != nil {
		return err
	}
	if !installed {
		return ErrNotInstalled
	}
	// A closed browser tab must not interrupt a half-applied change.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), applyTimeout)
	defer cancel()
	restore, err := s.apply(ctx, name, "reload")
	if err != nil {
		return err
	}
	if err := s.config.Store.SetPanelDomain(ctx, name); err != nil {
		return errors.Join(err, restore())
	}
	return nil
}

// apply validates and activates the configuration for one panel hostname. The
// returned function restores the previous configuration.
func (s *Service) apply(ctx context.Context, domain, action string) (func() error, error) {
	path := s.path("etc/caddy/Caddyfile")
	previous, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read Caddy configuration: %w", err)
	}
	candidate := path + ".redlaunch-new"
	if err := writeFile(candidate, s.render(domain)); err != nil {
		return nil, fmt.Errorf("write Caddy configuration: %w", err)
	}
	defer os.Remove(candidate)
	// Validate as the service user, so the check cannot leave root-owned files
	// in Caddy's data directory.
	if _, err := s.config.Runner.Run(ctx, "runuser", "-u", "caddy", "--", "env", "HOME=/var/lib/caddy",
		"caddy", "validate", "--config", candidate, "--adapter", "caddyfile"); err != nil {
		return nil, fmt.Errorf("validate Caddy configuration: %w", err)
	}
	if err := os.Rename(candidate, path); err != nil {
		return nil, fmt.Errorf("activate Caddy configuration: %w", err)
	}
	restore := func() error {
		if err := writeFile(path, string(previous)); err != nil {
			return fmt.Errorf("restore Caddy configuration: %w", err)
		}
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), applyTimeout)
		defer cancel()
		_, err := s.config.Runner.Run(restoreCtx, "systemctl", action, "caddy.service")
		return err
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", action, "caddy.service"); err != nil {
		return nil, errors.Join(fmt.Errorf("%s Caddy: %w", action, err), restore())
	}
	return restore, nil
}

func (s *Service) render(domain string) string {
	config := caddy.Config{ManagementUpstream: s.config.PanelAddress}
	if domain != "" {
		config.ManagementDomains = []application.RedlaunchDomain{{Name: domain}}
	}
	return globalOptions + caddy.Render(config)
}

func (s *Service) path(name string) string {
	return filepath.Join(s.config.Root, filepath.FromSlash(name))
}

func writeFile(path, contents string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".redlaunch-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, writeErr := temporary.WriteString(contents)
	if err := errors.Join(writeErr, temporary.Chmod(0o644), temporary.Sync(), temporary.Close()); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

func portFree(port string) error {
	listener, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return err
	}
	return listener.Close()
}

func fetchSigningKey(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, signingKeyURL, nil)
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
	return io.ReadAll(io.LimitReader(response.Body, maxSigningKeySize))
}
