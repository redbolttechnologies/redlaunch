package proxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"redlaunch/internal/native/job"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

type fakeRunner struct {
	root  string
	calls []string
	// fail maps a command prefix to its error.
	fail map[string]error
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	call := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, call)
	for prefix, err := range f.fail {
		if strings.HasPrefix(call, prefix) {
			return "", err
		}
	}
	if name == "dpkg-query" {
		return "", errors.New("no packages found")
	}
	if name == "apt-get" && strings.Contains(call, " install ") {
		return "", system.WriteFile(filepath.Join(f.root, "etc/caddy/Caddyfile"), "packaged\n", 0o644)
	}
	return "", nil
}

func (f *fakeRunner) called(prefix string) int {
	count := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			count++
		}
	}
	return count
}

func newService(t *testing.T) (*Service, *fakeRunner, *store.Store) {
	t.Helper()
	root := t.TempDir()
	database, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	runner := &fakeRunner{root: root, fail: map[string]error{}}
	service, err := New(Config{
		Store: database, Runner: runner, PanelAddress: "127.0.0.1:8080", Root: root,
		FetchKey: func(context.Context) ([]byte, error) {
			return []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\n"), nil
		},
		PortFree: func(string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return service, runner, database
}

func install(t *testing.T, service *Service, domain string) job.Progress {
	t.Helper()
	if err := service.StartInstall(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	if err := service.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	progress, ok := service.Progress()
	if !ok {
		t.Fatal("no progress")
	}
	return progress
}

func readConfig(t *testing.T, service *Service) string {
	t.Helper()
	contents, err := os.ReadFile(service.path("etc/caddy/Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func TestInstallConfiguresCaddy(t *testing.T) {
	service, runner, _ := newService(t)
	progress := install(t, service, " Panel.Example.com ")
	if progress.State != "complete" || progress.Err != nil {
		t.Fatalf("progress = %+v", progress)
	}
	if installed, err := service.Installed(t.Context()); err != nil || !installed {
		t.Fatalf("installed = %t, %v", installed, err)
	}
	config := readConfig(t, service)
	for _, want := range []string{"admin unix//run/caddy/admin.sock", "panel.example.com {", "reverse_proxy 127.0.0.1:8080"} {
		if !strings.Contains(config, want) {
			t.Errorf("configuration lacks %q:\n%s", want, config)
		}
	}
	preferences, err := os.ReadFile(service.path("etc/apt/preferences.d/redlaunch-caddy"))
	if err != nil || !strings.Contains(string(preferences), "Pin: release *\nPin-Priority: -1") {
		t.Fatalf("preferences = %q, %v", preferences, err)
	}
	if runner.called("apt-get -o DPkg::Lock::Timeout=120 -o APT::Update::Error-Mode=any update") != 1 {
		t.Fatalf("repository errors are not strict: %q", runner.calls)
	}
	if err := service.StartInstall(t.Context(), ""); !errors.Is(err, ErrAlreadyInstalled) {
		t.Fatalf("second installation error = %v", err)
	}
}

func TestInstallRefusesExistingCaddy(t *testing.T) {
	service, runner, database := newService(t)
	if err := system.WriteFile(service.path("etc/caddy/Caddyfile"), "mine\n", 0o644); err != nil {
		t.Fatal(err)
	}
	progress := install(t, service, "")
	if progress.State != "failed" || !errors.Is(progress.Err, ErrAlreadyInstalled) {
		t.Fatalf("progress = %+v", progress)
	}
	if readConfig(t, service) != "mine\n" || runner.called("apt-get") != 0 {
		t.Fatalf("existing installation was touched: %q", runner.calls)
	}
	if state, _ := database.ComponentState(t.Context(), component); state != "" {
		t.Fatalf("state = %q", state)
	}
}

func TestInstallRefusesBusyPort(t *testing.T) {
	service, runner, _ := newService(t)
	service.config.PortFree = func(port string) error {
		if port == "443" {
			return errors.New("in use")
		}
		return nil
	}
	progress := install(t, service, "")
	if !errors.Is(progress.Err, ErrPortInUse) || runner.called("apt-get") != 0 {
		t.Fatalf("progress = %+v, calls = %q", progress, runner.calls)
	}
}

func TestInstallRejectsUnexpectedSigningKey(t *testing.T) {
	service, runner, _ := newService(t)
	service.config.FetchKey = func(context.Context) ([]byte, error) { return []byte("<html>"), nil }
	if progress := install(t, service, ""); progress.State != "failed" || runner.called("apt-get") != 0 {
		t.Fatalf("progress = %+v", progress)
	}
}

func TestInstallCanBeRepeatedAfterFailure(t *testing.T) {
	service, runner, _ := newService(t)
	runner.fail["systemctl restart"] = errors.New("start failed")
	progress := install(t, service, "")
	if progress.State != "failed" || progress.Stages[3].State != "failed" {
		t.Fatalf("progress = %+v", progress)
	}
	if installed, _ := service.Installed(t.Context()); installed {
		t.Fatal("a failed installation was recorded as installed")
	}
	// Caddy now exists, but it belongs to the panel's own attempt.
	delete(runner.fail, "systemctl restart")
	if progress := install(t, service, ""); progress.State != "complete" {
		t.Fatalf("repeated progress = %+v", progress)
	}
}

func TestSetDomainRollsBack(t *testing.T) {
	service, runner, _ := newService(t)
	if err := service.SetDomain(t.Context(), "panel.example.com"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("error before installation = %v", err)
	}
	install(t, service, "old.example.com")
	before := readConfig(t, service)
	for _, command := range []string{"runuser", "systemctl reload"} {
		runner.fail[command] = errors.New("rejected")
		if err := service.SetDomain(t.Context(), "new.example.com"); err == nil {
			t.Fatalf("%s failure was ignored", command)
		}
		delete(runner.fail, command)
		if readConfig(t, service) != before {
			t.Fatalf("%s failure left a changed configuration", command)
		}
		if domain, _ := service.Domain(t.Context()); domain != "old.example.com" {
			t.Fatalf("%s failure saved domain %q", command, domain)
		}
	}
	if err := service.SetDomain(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readConfig(t, service), "example.com") {
		t.Fatal("removed domain is still served")
	}
}

func TestValidateDomain(t *testing.T) {
	for _, value := range []string{"localhost", "192.0.2.1", "a.example.com {", "a.example.com\nb", "https://a.example.com", "*.example.com"} {
		if _, err := ValidateDomain(value); !errors.Is(err, ErrDomainInvalid) {
			t.Errorf("ValidateDomain(%q) = %v", value, err)
		}
	}
}
