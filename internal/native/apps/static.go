package apps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

// Static sites are served by a second Caddy process. The main one can read the
// server's certificate keys, which an uploaded symbolic link would publish.
// This one can read nothing that is not readable for every local user.
const (
	staticUnit   = "redlaunch-static.service"
	staticUser   = "redlaunch-static"
	staticConfig = "/etc/caddy/redlaunch-static.Caddyfile"
	staticSocket = "/run/redlaunch-static/admin.sock"
)

func renderStaticUnit(sandbox []string) string {
	return `# Written by Redlaunch Native. Changes are overwritten.
[Unit]
Description=Static sites managed by Redlaunch Native
Wants=network-online.target
After=network-online.target

[Service]
Type=notify
User=` + staticUser + `
Group=` + staticUser + `
Environment=HOME=/var/lib/redlaunch-static
ExecStart=/usr/bin/caddy run --config ` + staticConfig + ` --adapter caddyfile
ExecReload=/usr/bin/caddy reload --config ` + staticConfig + ` --adapter caddyfile --address unix/` + staticSocket + `
Restart=on-failure
RestartSec=5
TimeoutStopSec=10
RuntimeDirectory=redlaunch-static
RuntimeDirectoryMode=0700
StateDirectory=redlaunch-static
StateDirectoryMode=0700
` + strings.Join(sandbox, "\n") + `

[Install]
WantedBy=multi-user.target
`
}

func renderStaticConfig(applications []store.Application) string {
	var b strings.Builder
	b.WriteString("# Written by Redlaunch Native. Changes are overwritten.\n{\n\tadmin unix/" + staticSocket + "\n\tauto_https off\n\tpersist_config off\n}\n")
	for _, a := range applications {
		b.WriteString("\nhttp://:" + strconv.Itoa(a.Port) + " {\n\tbind 127.0.0.1\n\troot * " + directory(a.Name) + "/app\n")
		b.WriteString("\t@hidden {\n\t\tpath_regexp /\\.\n\t\tnot path /.well-known/*\n\t}\n\terror @hidden 404\n")
		if a.Fallback {
			b.WriteString("\ttry_files {path} {path}/ /index.html\n")
		}
		b.WriteString("\tfile_server\n\thandle_errors 404 {\n\t\trewrite * /404.html\n\t\tfile_server\n\t}\n}\n")
	}
	return b.String()
}

// syncStatic makes the static server match the saved applications.
func (s *Service) syncStatic(ctx context.Context) error {
	all, err := s.config.Store.Applications(ctx)
	if err != nil {
		return err
	}
	var sites []store.Application
	for _, a := range all {
		if a.Type == TypeStatic {
			sites = append(sites, a)
		}
	}
	config := s.path(staticConfig)
	previous, readErr := os.ReadFile(config)
	if len(sites) == 0 {
		if readErr != nil {
			return nil
		}
		if _, err := s.config.Runner.Run(ctx, "systemctl", "disable", "--now", "--quiet", staticUnit); err != nil {
			return fmt.Errorf("stop the static site server: %w", err)
		}
		if err := s.removeUnit(ctx, staticUnit); err != nil {
			return err
		}
		return os.Remove(config)
	}
	sandbox, err := s.Sandbox(ctx)
	if err != nil {
		return err
	}
	if _, err := s.ensureUser(ctx, staticUser, "/nonexistent", "/usr/sbin/nologin"); err != nil {
		return err
	}
	contents := renderStaticConfig(sites)
	if err := system.WriteFile(config, contents, 0o644); err != nil {
		return fmt.Errorf("write the static site configuration: %w", err)
	}
	if err := s.writeUnit(ctx, staticUnit, renderStaticUnit(sandbox.Options)); err != nil {
		return err
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "enable", "--now", "--quiet", staticUnit); err != nil {
		return fmt.Errorf("start the static site server: %w", err)
	}
	if string(previous) == contents || len(previous) == 0 {
		return nil
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "reload", staticUnit); err != nil {
		// Keep the file in step with the running server, so the next change
		// is not mistaken for an applied one.
		return errors.Join(fmt.Errorf("reload the static site server: %w", err), system.WriteFile(config, string(previous), 0o644))
	}
	return nil
}
