//go:build !linux

package apps

func never() bool { return false }

// optionalSandbox lets the package be tested on a developer's computer.
var optionalSandbox = []sandboxOption{
	{"NoNewPrivileges=yes", never},
	{"ProtectProc=invisible", never},
}
