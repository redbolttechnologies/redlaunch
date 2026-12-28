# Spec: Redlaunch Native

**Status:** Accepted. Phases 0 to 6 are complete. See the
[operator guide](redlaunch-native.md) for what is available.

Redlaunch Native is a small control panel for a single Linux VPS that does not
use Docker. It installs Caddy, databases, and language runtimes directly on the
server, and runs applications as systemd services. LXC VPSes are the main
target, but nothing in it is specific to LXC.

Values marked *(proposed)* were chosen while writing this spec and were not
discussed beforehand. See also the
[LXC check results](redlaunch-native-lxc-check.md).

## Goals

- Install Caddy during first-run setup and manage its routes.
- Install PostgreSQL, MariaDB, or MySQL natively and keep Redlaunch's managed
  database features.
- Install, track, and update Bun, .NET, JDK, Python, and Go.
- Run applications as isolated systemd services, or serve them as static sites.
- Stay a single self-contained binary with SQLite, server-rendered HTML, HTMX,
  and minimal Alpine.js.

## Out of scope for v1

- Creating or managing containers, and managing more than one server
- Alpine Linux, or any system without systemd
- Servers behind NAT where ports 80 and 443 are not reachable
- Git pull, builds run by the panel, release directories, and rollback to an
  earlier release. Only a failed zip deployment is undone
- Multiple processes in one application, and scheduled application jobs
- Running MariaDB and MySQL on the same server
- Automated major database upgrades
- Automatic updates of any kind
- Redis, off-server backup storage, and migration to or from Redlaunch
- Adopting an existing Caddy or database installation

## Product structure

Redlaunch Native is a separate application in this repository:

- Its entry point is `cmd/redlaunch-native`. Redlaunch gets no "no Docker" mode.
- Both products share packages and are released under the same version tag.
- Shared code is extracted only when Native needs it, without changing
  Redlaunch's behavior.

| Treatment | Code |
| --- | --- |
| Reuse mostly as is | `auth`, `config`, `metrics`, `systemd`, design system, CSS |
| Extract, then share | Database SQL drivers and workspace, backup scheduling, Caddyfile rendering, SSH keys, API tokens, OAuth, MCP transport |
| Not used | Compose, registry, container import, editing, and versions |

Two boundaries need work during extraction:

- `managedEngineDriver` already separates SQL from orchestration, but
  `ManagedDatabaseRunner` takes Compose project directories and
  `compose.MySQLFlavor`. It needs an engine-neutral interface with a Compose
  implementation and a native one.
- `internal/handler` embeds its templates and depends on Docker concepts
  throughout. Native gets its own handler package and shares only the layout,
  styles, and partials that are truly common.

Native has its own SQLite schema and migrations. It does not reuse Redlaunch's
migration history.

## Supported systems

| System | amd64 | arm64 |
| --- | --- | --- |
| Debian 12, 13 | Yes | Yes, without MySQL |
| Ubuntu 24.04, 26.04 | Yes | Yes, without MySQL |

systemd is required, and ports 80 and 443 must be publicly reachable over IPv4
or IPv6. MySQL's apt repository has no arm64 packages for these releases, so
the panel shows MySQL as unavailable there and suggests MariaDB.

Containers must allow systemd's mount-based sandboxing. On LXC and
Proxmox hosts this usually means enabling nesting. Without it, the Caddy and
MariaDB packages can fail to start, and Debian 13 itself does not boot cleanly.

## Privileges and network access

- The panel runs as a root systemd service, because it installs packages,
  creates users, and writes units. Access to the panel is therefore equivalent
  to root access, and the documentation must say so.
- It listens on `127.0.0.1` only. Until a domain is set, it is reached through
  an SSH tunnel. Afterwards, Caddy serves it over HTTPS.
- Applications never run as root.
- Commands run with explicit arguments, never through a shell. An application's
  start command is parsed into an argument list and validated before it is
  written to a unit file.

## Installation and first run

The install script:

1. Checks the OS, architecture, systemd, and that ports 80 and 443 are free.
   It also starts a short-lived sandboxed service, and stops with instructions
   for the hosting provider if that fails.
2. Refuses to continue if Docker-based Redlaunch is present.
3. Downloads the release binary and verifies its checksum.
4. Installs the systemd service, asks for the first user's email address and
   password, and starts the panel.

The first-run screen then installs Caddy from its official apt repository and
asks for the panel's domain. Caddy is mandatory. Databases and runtimes are
optional next steps.

If Caddy or a database engine is already installed, the panel refuses to manage
it and explains why. It does not modify the existing configuration.

### Layout *(proposed)*

| Path | Contents |
| --- | --- |
| `/opt/redlaunch-native/bin` | Current and previous panel binary |
| `/opt/redlaunch-native/runtimes/<runtime>/<line>/<version>` | Installed runtimes. `current` links to the build in use |
| `/var/lib/redlaunch-native` | Panel database and state |
| `/var/lib/redlaunch-native/backups` | Database backups |
| `/srv/redlaunch/applications/<name>` | Per-application directory |

## Runtimes

| Runtime | Source | Version line |
| --- | --- | --- |
| Bun | GitHub releases | Minor, such as 1.5 |
| .NET SDK | Microsoft release metadata | Channel, such as 10.0 |
| JDK | Eclipse Temurin | Major, such as 25 |
| Python | `python-build-standalone` | Minor, such as 3.14 |
| Go | go.dev | Minor, such as 1.27 |

- Downloads are verified against the checksum published by the source. An
  archive without a matching checksum is not installed.
- Several versions of a runtime can be installed side by side. One can be marked
  as the server default on `PATH`.
- The panel records each runtime's exact version, source, install date, and the
  applications using it.
- Python has no official Linux binaries, so the UI names the actual source. The
  build date is part of the version, because the same Python release is rebuilt
  when a bundled library gets a fix.
- Available lines are those the source still supports: every supported Go, .NET,
  and Python line, long-term and newest JDK releases, and the two newest Bun
  lines. Bun publishes no support dates, so only its newest line counts as
  updated.
- A new build runs once as an unprivileged user before it is activated.
- The server default is a set of links in `/usr/local/bin`. The panel never
  replaces a file there that it did not create.
- .NET needs the system's ICU library, which is installed with it.

### Updates

- The panel checks once a day and shows available updates and end-of-life
  warnings. A failed check never affects running applications.
- Nothing is installed until a user selects **Update**.
- A runtime update stays within its version line. It is installed next to the
  current build, switched atomically, and the previous build is kept for
  rollback.
- After a switch, the panel offers to restart affected applications.
- A version cannot be removed while an application uses it.

## Applications

There are two types:

| Type | Behavior |
| --- | --- |
| Service | One systemd service with a start command, runtime version, and localhost port |
| Static site | Files served by Caddy, with no process of its own |

Every application has its own Linux user and directory:

```text
<name>/
  app/          uploaded files
  data/         files that must survive an upload, and the service's HOME
  vars.env      non-secret variables
  secrets.env   secrets
```

- The environment files sit outside the upload directory, so a deploy cannot
  overwrite them and Caddy cannot serve them.
- Both files are always created and are loaded through systemd's
  `EnvironmentFile`. This does not perform Docker Compose interpolation, so
  the shared parser must not assume Compose semantics.
- The files are owned by root and readable only by that application's group.
  Applications cannot read each other's files.
- Services restart on failure and start at boot. Logs come from the journal.
- Units use systemd sandboxing. File permissions remain the main barrier between
  applications, because some options depend on the host.
- Some LXC images disable sandboxing options for every service. Application
  units mask `zzz-lxc-service.conf` for themselves only.
- Before using an option, the panel tests that it takes effect. Options that are
  ignored or prevent a service from starting are left out, and the panel reports
  the reduced isolation.
- Command lines are visible to other local users, so the UI warns against
  putting secrets in a start command.
- The panel assigns each service a unique localhost port, provided as `PORT`
  *(proposed)*. The application must bind to `127.0.0.1`.
- Static sites are served by a second Caddy process with its own unprivileged
  user, and the main Caddy proxies to it. The main one can read the certificate
  keys, so an uploaded symbolic link could otherwise publish them. The second one
  reads only what every local user can read.
- Localhost ports and databases are reachable by every local process.
  Applications are separated by user and credentials, not by network.
- Domains, paths, and proxy settings work as in Redlaunch. The generated
  Caddyfile is validated before Caddy reloads.

Deleting an application removes its service, routes, SSH keys, API tokens, and
user. Its files are deleted only if a separate checkbox is selected. Files that
are kept are reassigned to root, so a later user cannot inherit them through a
reused user ID.

## Deployment

Files are uploaded by the user or CI, as a zip or over SSH. The panel does not
build anything.

### Zip upload

A zip is uploaded on the application's page, when an application is created, or
through the API. It replaces everything in `app/` and nothing else.

- The zip is received and unpacked in `applications/.deployments`, which only root
  can read. It is not trusted: unsafe paths, links that lead outside, and special
  files reject the whole upload. The size, unpacked size, and number of entries
  are limited, and free disk space is checked before unpacking.
- A single top-level folder is left out. The result says so.
- The service is stopped before its files are replaced, and always started
  afterwards. If it was running before and the new version does not keep running,
  the previous files are restored and started. Otherwise the new files stay.
- An interrupted replacement is undone when the panel starts again.
- One application is deployed only once at a time. The upload can be cancelled;
  once it is complete, the deployment finishes without the client.
- API tokens need a separate permission to deploy, because it runs new code. Tokens
  created before it existed can only restart.
- The panel keeps no history of deployments, since those made over SSH would be
  missing. MCP offers no uploads.

### Upload over SSH

1. Upload to the application directory with `rsync` over SSH, as the
   application's user.
2. Run any build or migration commands over SSH. The selected runtime is on that
   user's `PATH`. The full .NET SDK and JDK are installed for this reason.
3. Restart the application by calling the panel API with a token limited to that
   application. The API can be called on `127.0.0.1` from the same SSH session.

### SSH keys

Unlike Redlaunch, there is no shared deploy account. Each key belongs to one
application and logs in as that application's user, with no `sudo` rights. The
private key is shown once and never stored. Revoking a key removes its line from
`authorized_keys` and preserves lines the panel does not manage.

The user's home is the application directory. It and the SSH files in it belong to
root, so an application cannot give itself access.

## Databases

| Engine | Source | Default version |
| --- | --- | --- |
| PostgreSQL | PostgreSQL apt repository | 18 |
| MariaDB | MariaDB apt repository | 11.8 |
| MySQL | MySQL apt repository | 8.4 LTS |

PostgreSQL 16 and 17, MariaDB 12.3, and MySQL 9.7 LTS can be selected instead.
MySQL publishes packages for x86-64 only.

- A server can run PostgreSQL together with either MariaDB or MySQL. MariaDB and
  MySQL packages conflict with each other.
- The major version is selected at installation, with one major version per
  engine.
- Engines listen on localhost only. Remote access uses an SSH tunnel. MySQL
  listens on all interfaces by default, so its configuration is written before
  the package is installed.
- An `apt-get update` error for a vendor repository stops the installation.
  Packages are pinned to the vendor repository, and the installed version's
  origin is checked. Otherwise apt can silently install the distribution's
  version instead.
- The panel administers engines over their local sockets and stores no
  administrator password.
- Databases, users, grants, connection details, logs, dump import, and the SQL
  workspace work as in Redlaunch. Generated passwords are shown once.
- Database and user names are unique across engines.
- SQL entered by a person runs in a client process with its own unprivileged
  Linux user. In PostgreSQL it has the rights of the database's owner, in MariaDB
  and MySQL those of a temporary account that can use this database only.
  Statements and passwords are never passed as process arguments.
- Minor updates are applied through apt when a user selects **Update**, after a
  warning about the restart.
- Major upgrades are documented as backup, reinstall, and restore.
- An engine cannot be removed while it holds managed databases, or databases that
  were created without the panel.

### Backups

Scheduled backups, retention, manual backups, and restore work as in Redlaunch,
using systemd timers and each engine's native dump tools. Backups can be
downloaded from the panel and are kept when a database is deleted or an engine is
removed. A new database with the same name on the same engine can restore them.

Backups are stored only on the server. The UI must state that losing the server
also loses every backup that has not been downloaded.

## Other v1 features

- Password and Google sign-in, and user management
- Dashboard metrics. CPU usage is read from cgroup counters, because
  `/proc/stat` can show the host's usage inside a container. Load average is not
  shown. Disk size is labeled as the filesystem's, since it can be the host's.
- Server-wide and application-scoped API tokens
- MCP server

### MCP

MCP covers applications, environment files, domains, databases, logs, and
installing or updating runtimes. As in Redlaunch, changes require explicit
opt-in and secret values are never returned. Installing or removing a database
engine and updating the panel are not available through MCP. Neither are SQL,
SSH keys, API tokens, and removing a runtime.

Clients connect over HTTP and are approved in the browser with OAuth. There is
no local (stdio) mode. `/mcp/read` offers only tools that read; choosing
`/mcp/manage` and approving it is the opt-in for changes. Environment variables
are returned by name only. A generated database password is stored as a secret
of an application instead of being returned.

## Self-update

1. Check the latest release and verify the binary's checksum.
2. Snapshot the panel's SQLite database.
3. Keep the previous binary, switch to the new one, and restart.
4. If the health check fails, restore the previous binary and the snapshot.

The switch and rollback run in a separate systemd unit, because the panel cannot
supervise its own restart. That unit runs the previous binary, which is known to
work. An update interrupted by a reboot is rolled back at the next boot. Applications, Caddy, and databases keep running.

Native publishes its own manifest, `redlaunch-native-release.json`, and leaves
`redlaunch-release.json` unchanged. Existing Redlaunch installations validate
that file strictly and must keep updating.

## Delivery plan

| Phase | Result |
| --- | --- |
| 0. LXC check | Complete. Findings are included in this spec |
| 1. Extraction | Complete. Caddyfile rendering, HTTP security checks, and shared assets are separate packages, and metrics can read cgroup counters |
| 2. Panel shell | Complete. Installer, sign-in, Caddy, dashboard, and self-update |
| 3. Runtimes | Complete. Install, track, update, roll back, and remove |
| 4. Applications | Complete. Services, static sites, domains, logs, SSH keys, and API tokens |
| 5. Databases | Complete. Engines, users, backups, restore, and SQL workspace |
| 6. MCP | Complete. Read-only and read-and-change connections with browser approval |

Extraction in phase 1 covers what phase 2 needs. Database code is extracted at
the start of phase 5, so its boundary is designed against a real second user.

### Still to verify

- The release workflow and an update from a real GitHub release
- Installation on x86-64, and on a real Proxmox host or commercial LXC VPS,
  before the first release
- Public HTTPS certificates

## Testing

- Unit tests: unit-file and Caddyfile rendering, start-command parsing, version
  comparison, and release metadata parsing
- Security tests: path traversal, archive extraction, unit-file injection, and
  access between applications
- Integration tests: package installation, services, and databases on each
  supported OS, in disposable systemd environments
- Release test: self-update, including a failed health check and rollback
- The existing Redlaunch test suite must pass after every extraction

## Repository changes

- `AGENTS.md` scopes its container, label, and Compose rules to Redlaunch and has
  separate rules for Native.
- The release workflow builds Native binaries for amd64 and arm64.
- Native has its own [operator guide](redlaunch-native.md).
