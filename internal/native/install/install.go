// Package install checks whether a server can run Redlaunch Native and writes
// the panel's own systemd units.
package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"redlaunch/internal/native/system"
)

const (
	// BinaryDirectory holds the current and previous panel program.
	BinaryDirectory = "/opt/redlaunch-native/bin"
	// BinaryName is the current panel program.
	BinaryName = "redlaunch-native"
	// PreviousName is the program that supervises an update and is restored
	// when the update fails.
	PreviousName = BinaryName + ".previous"
	// PendingName exists while an update has to be finished or rolled back.
	PendingName = "update-pending"

	// PanelUnit runs the panel. UpdateUnit replaces its program.
	PanelUnit  = "redlaunch-native.service"
	UpdateUnit = "redlaunch-native-update.service"
)

// The panel stops only after a running package installation has finished,
// because interrupting it can leave the server half configured.
const panelUnit = `[Unit]
Description=Redlaunch Native control panel
Wants=network-online.target
After=network-online.target

[Service]
Type=notify
ExecStart=` + BinaryDirectory + "/" + BinaryName + ` serve
EnvironmentFile=-/etc/redlaunch-native.env
Restart=on-failure
RestartSec=2
KillMode=mixed
TimeoutStopSec=11min

[Install]
WantedBy=multi-user.target
`

// The update unit is also started at boot, so an update interrupted by a
// reboot is finished or rolled back.
const updateUnit = `[Unit]
Description=Redlaunch Native update
ConditionPathExists=` + BinaryDirectory + "/" + PendingName + `

[Service]
Type=oneshot
ExecStart=` + BinaryDirectory + "/" + PreviousName + ` apply-update
EnvironmentFile=-/etc/redlaunch-native.env
TimeoutStartSec=30min

[Install]
WantedBy=multi-user.target
`

const sandboxHelp = `this server blocks the systemd sandboxing that Caddy, databases, and applications need.
Ask the hosting provider to allow it. For LXC containers this means enabling nesting
(on Proxmox: Options > Features > Nesting). Then restart the server and run the installer again`

var supportedSystems = map[string][]string{
	"debian": {"12", "13"},
	"ubuntu": {"24.04", "26.04"},
}

// Host is the server being checked or configured.
type Host struct {
	Runner system.Runner
	// Root prefixes every file path, for tests.
	Root string
	// PortFree returns an error when a TCP port cannot be used.
	PortFree func(port string) error
}

// Check returns every reason why the panel cannot be installed.
func (h Host) Check(ctx context.Context) error {
	problems := []error{h.checkSystem()}
	if _, err := os.Stat(h.path("/run/systemd/system")); err != nil {
		// The remaining checks need systemd.
		return errors.Join(append(problems, errors.New("systemd is not running on this server"))...)
	}
	problems = append(problems, h.checkRedlaunch())
	portFree := h.PortFree
	if portFree == nil {
		portFree = system.PortFree
	}
	for _, port := range []string{"80", "443", "8080"} {
		if err := portFree(port); err != nil {
			problems = append(problems, fmt.Errorf("port %s is already in use", port))
		}
	}
	return errors.Join(append(problems, h.checkSandbox(ctx))...)
}

func (h Host) checkSystem() error {
	contents, err := os.ReadFile(h.path("/etc/os-release"))
	if err != nil {
		return errors.New("the operating system could not be identified")
	}
	values := map[string]string{}
	for line := range strings.Lines(string(contents)) {
		if key, value, found := strings.Cut(strings.TrimSpace(line), "="); found {
			values[key] = strings.Trim(value, `"'`)
		}
	}
	for _, version := range supportedSystems[values["ID"]] {
		if values["VERSION_ID"] == version {
			return nil
		}
	}
	return errors.New("this operating system is not supported; use Debian 12 or 13, or Ubuntu 24.04 or 26.04")
}

// checkRedlaunch looks for the files Docker-based Redlaunch leaves on a server.
// Both products manage ports 80 and 443.
func (h Host) checkRedlaunch() error {
	for _, pattern := range []string{
		"/opt/redlaunch",
		"/var/lib/docker/volumes/redlaunch_app-data",
		"/etc/systemd/system/redlaunch-backup-*",
	} {
		if matches, _ := filepath.Glob(h.path(pattern)); len(matches) > 0 {
			return errors.New("Docker-based Redlaunch is present on this server; Redlaunch Native needs a server of its own")
		}
	}
	return nil
}

// checkSandbox starts two short-lived services. The first shows that sandboxed
// services start, the second that the sandbox takes effect.
func (h Host) checkSandbox(ctx context.Context) error {
	sandboxed := func(command ...string) error {
		_, err := h.Runner.Run(ctx, "systemd-run", append([]string{"--wait", "--collect", "--quiet", "--service-type=exec",
			"--property=ProtectSystem=strict", "--property=ProtectHome=yes",
			"--property=PrivateTmp=yes", "--property=PrivateDevices=yes"}, command...)...)
		return err
	}
	if sandboxed("/usr/bin/true") != nil {
		return errors.New(sandboxHelp)
	}
	const probe = "/usr/.redlaunch-native-probe"
	if sandboxed("/usr/bin/touch", probe) == nil {
		_ = os.Remove(h.path(probe))
		return errors.New(sandboxHelp)
	}
	return nil
}

// WriteUnits installs or refreshes the panel's systemd units.
func (h Host) WriteUnits(ctx context.Context) error {
	for name, contents := range map[string]string{PanelUnit: panelUnit, UpdateUnit: updateUnit} {
		if err := system.WriteFile(h.path("/etc/systemd/system/"+name), contents, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	if _, err := h.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd: %w", err)
	}
	if _, err := h.Runner.Run(ctx, "systemctl", "enable", "--quiet", PanelUnit, UpdateUnit); err != nil {
		return fmt.Errorf("enable the panel: %w", err)
	}
	return nil
}

func (h Host) path(name string) string {
	return filepath.Join("/", h.Root, filepath.FromSlash(name))
}
