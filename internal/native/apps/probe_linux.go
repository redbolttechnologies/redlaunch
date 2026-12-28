package apps

import (
	"errors"
	"os"
	"strings"
	"syscall"
)

var optionalSandbox = []sandboxOption{
	{"NoNewPrivileges=yes", func() bool { return processStatus("NoNewPrivs") == "1" }},
	{"CapabilityBoundingSet=", func() bool { return strings.Trim(processStatus("CapBnd"), "0") == "" }},
	{"RestrictSUIDSGID=yes", func() bool {
		file, err := os.CreateTemp("", "probe-")
		if err != nil {
			return false
		}
		defer file.Close()
		return errors.Is(syscall.Fchmod(int(file.Fd()), syscall.S_ISUID|0o700), syscall.EPERM)
	}},
	// Without the filter, a program with several threads gets EINVAL.
	{"RestrictNamespaces=yes", func() bool { return errors.Is(syscall.Unshare(syscall.CLONE_NEWUSER), syscall.EPERM) }},
	{"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK", func() bool {
		descriptor, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW, 0)
		if err == nil {
			_ = syscall.Close(descriptor)
		}
		return errors.Is(err, syscall.EAFNOSUPPORT)
	}},
	{"ProtectProc=invisible", func() bool {
		_, err := os.Stat("/proc/1")
		return errors.Is(err, os.ErrNotExist)
	}},
	{"ProtectKernelTunables=yes", func() bool { return readOnly("/proc/sys") }},
	{"ProtectControlGroups=yes", func() bool { return readOnly("/sys/fs/cgroup") }},
}

func processStatus(field string) string {
	contents, _ := os.ReadFile("/proc/self/status")
	for line := range strings.Lines(string(contents)) {
		if value, found := strings.CutPrefix(line, field+":"); found {
			return strings.TrimSpace(value)
		}
	}
	return "unknown"
}

func readOnly(path string) bool {
	const readOnlyFlag = 1
	var state syscall.Statfs_t
	return syscall.Statfs(path, &state) == nil && state.Flags&readOnlyFlag != 0
}
