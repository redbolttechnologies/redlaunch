package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"redlaunch/internal/native/system"
)

type runner func(call string) error

func (r runner) Run(_ context.Context, name string, args ...string) (string, error) {
	return "", r(strings.Join(append([]string{name}, args...), " "))
}

// sandboxWorks behaves like a server where sandboxed services start and cannot
// write to /usr.
func sandboxWorks(call string) error {
	if strings.Contains(call, "/usr/bin/touch") {
		return errors.New("read-only file system")
	}
	return nil
}

func newHost(t *testing.T, id, version string) Host {
	t.Helper()
	host := Host{Runner: runner(sandboxWorks), Root: t.TempDir(), PortFree: func(string) error { return nil }}
	if err := system.WriteFile(host.path("/etc/os-release"), "ID="+id+"\nVERSION_ID=\""+version+"\"\n", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(host.path("/run/systemd/system"), 0o755); err != nil {
		t.Fatal(err)
	}
	return host
}

func TestCheckSystems(t *testing.T) {
	for _, test := range []struct {
		id, version string
		supported   bool
	}{
		{"debian", "12", true}, {"debian", "13", true}, {"ubuntu", "24.04", true}, {"ubuntu", "26.04", true},
		{"debian", "11", false}, {"ubuntu", "25.10", false}, {"alpine", "3.22", false},
	} {
		if err := newHost(t, test.id, test.version).Check(t.Context()); (err == nil) != test.supported {
			t.Errorf("%s %s: %v", test.id, test.version, err)
		}
	}
}

func TestCheckRefusals(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*Host)
		want   string
	}{
		"no systemd":       {func(h *Host) { _ = os.RemoveAll(h.path("/run/systemd")) }, "systemd is not running"},
		"docker redlaunch": {func(h *Host) { _ = os.MkdirAll(h.path("/var/lib/docker/volumes/redlaunch_app-data"), 0o755) }, "Docker-based Redlaunch"},
		"busy port": {func(h *Host) {
			h.PortFree = func(port string) error {
				if port == "443" {
					return errors.New("in use")
				}
				return nil
			}
		}, "port 443"},
		"sandbox blocked": {func(h *Host) { h.Runner = runner(func(string) error { return errors.New("226") }) }, "nesting"},
		"sandbox ignored": {func(h *Host) { h.Runner = runner(func(string) error { return nil }) }, "nesting"},
	} {
		t.Run(name, func(t *testing.T) {
			host := newHost(t, "debian", "13")
			test.change(&host)
			if err := host.Check(t.Context()); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestWriteUnits(t *testing.T) {
	host := newHost(t, "debian", "13")
	var calls []string
	host.Runner = runner(func(call string) error { calls = append(calls, call); return nil })
	if err := host.WriteUnits(t.Context()); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(host.Root, "etc/systemd/system", UpdateUnit))
	if err != nil || !strings.Contains(string(contents), "ExecStart=/opt/redlaunch-native/bin/redlaunch-native.previous apply-update\n") {
		t.Fatalf("update unit = %q, %v", contents, err)
	}
	if len(calls) != 2 || calls[0] != "systemctl daemon-reload" {
		t.Fatalf("calls = %q", calls)
	}
}
