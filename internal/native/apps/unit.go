package apps

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"redlaunch/internal/native/runtimes"
	"redlaunch/internal/native/store"
)

const (
	// Directory contains one directory per application.
	Directory = "/srv/redlaunch/applications"

	unitDirectory = "/etc/systemd/system"
	unitPrefix    = "redlaunch-app-"
	userPrefix    = "app-"

	// lxcOverride is a drop-in some LXC images use to switch sandboxing off for
	// every service. A link of the same name to /dev/null in one unit's drop-in
	// directory restores it for that unit.
	lxcOverride = "zzz-lxc-service.conf"
)

// UserName returns the Linux user of an application.
func UserName(name string) string { return userPrefix + name }

func unitName(name string) string { return unitPrefix + name + ".service" }

func directory(name string) string { return filepath.Join(Directory, name) }

// arguments returns the program and its arguments with an absolute program
// path, because systemd does not search the application's PATH.
func (s *Service) arguments(a store.Application) ([]string, error) {
	args, err := parseCommand(a.Command, a.Port)
	if err != nil {
		return nil, err
	}
	program := args[0]
	uploads := filepath.Join(directory(a.Name), "app")
	switch {
	case filepath.IsAbs(program):
		args[0] = filepath.Clean(program)
	case strings.Contains(program, "/"):
		args[0] = filepath.Join(uploads, program)
		if !strings.HasPrefix(args[0], uploads+"/") {
			return nil, &InputError{Message: "The program must be inside the upload directory, or have an absolute path."}
		}
	default:
		if path, found := runtimes.Commands(a.Runtime, a.Line)[program]; found {
			args[0] = path
			return args, nil
		}
		for _, runtime := range runtimes.All {
			if _, found := runtimes.Commands(runtime.ID, "")[program]; found {
				return nil, &InputError{Message: fmt.Sprintf("Select a %s version to use %s.", runtime.Name, program)}
			}
		}
		for _, folder := range []string{"/usr/local/bin", "/usr/bin", "/bin"} {
			path := filepath.Join(folder, program)
			if info, err := os.Stat(s.path(path)); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
				args[0] = path
				return args, nil
			}
		}
		return nil, &InputError{Message: fmt.Sprintf("The program %q was not found. Use ./%s for a file in the upload directory.", program, program)}
	}
	return args, nil
}

// renderUnit writes the unit of a service. Every value comes from validated
// names, fixed paths, or quoted arguments.
func (s *Service) renderUnit(a store.Application, sandbox []string) (string, error) {
	args, err := s.arguments(a)
	if err != nil {
		return "", err
	}
	command, err := quoteArguments(args)
	if err != nil {
		return "", err
	}
	folder, user := directory(a.Name), UserName(a.Name)
	var b strings.Builder
	b.WriteString("# Written by Redlaunch Native. Changes are overwritten.\n[Unit]\n")
	b.WriteString("Description=Application " + a.Name + "\n")
	b.WriteString("Wants=network-online.target\nAfter=network-online.target\n")
	// Keep trying while a dependency, such as a database, is not ready.
	b.WriteString("StartLimitIntervalSec=0\n\n[Service]\nType=exec\n")
	b.WriteString("User=" + user + "\nGroup=" + user + "\n")
	b.WriteString("WorkingDirectory=" + folder + "/app\n")
	for _, variable := range runtimes.Environment(a.Runtime, a.Line) {
		b.WriteString("Environment=" + variable + "\n")
	}
	b.WriteString("Environment=HOME=" + folder + "/data\n")
	b.WriteString("Environment=PORT=" + strconv.Itoa(a.Port) + "\n")
	b.WriteString("EnvironmentFile=" + folder + "/vars.env\nEnvironmentFile=" + folder + "/secrets.env\n")
	b.WriteString("ExecStart=" + command + "\n")
	b.WriteString("Restart=on-failure\nRestartSec=5\nTimeoutStopSec=30\n")
	if a.Runtime == "jdk" {
		// Java reports a normal stop with this status.
		b.WriteString("SuccessExitStatus=143\n")
	}
	b.WriteString("UMask=0027\n")
	b.WriteString("ReadWritePaths=" + folder + "/app " + folder + "/data\n")
	for _, option := range sandbox {
		b.WriteString(option + "\n")
	}
	b.WriteString("\n[Install]\nWantedBy=multi-user.target\n")
	return b.String(), nil
}
