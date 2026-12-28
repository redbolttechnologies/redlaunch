# Redlaunch Native

Redlaunch Native is a control panel for one Linux VPS without Docker. This guide
covers installation, Caddy, sign-in, server metrics, applications, databases,
language runtimes, users, updates, and access for coding assistants. The
[spec](redlaunch-native-spec.md) describes the design.

> **Access to the panel is equivalent to root access.** It runs as root, because
> it installs packages and manages system services. Create accounts only for
> people you trust with the whole server.

## Requirements

- Debian 12 or 13, or Ubuntu 24.04 or 26.04, on amd64 or arm64
- systemd, and root access
- Free ports 80, 443, and 8080, with 80 and 443 reachable from the internet
- No existing Caddy installation and no Docker-based Redlaunch
- For LXC containers, a host that allows systemd sandboxing. This usually means
  enabling nesting (on Proxmox: **Options > Features > Nesting**)

## Install

Run the installer as root:

```sh
apt-get install -y curl
curl -fsSLO https://raw.githubusercontent.com/redbolttechnologies/redlaunch/master/install-native.sh
bash install-native.sh
```

With a `sudo` account, run `sudo apt-get install -y curl` and
`sudo bash install-native.sh` instead.

It downloads the program, verifies its checksum, checks the server, and asks for
the first user's email address and password. If a check fails, nothing is
installed. To install a specific release, set its version:

```sh
REDLAUNCH_NATIVE_VERSION=v0.1.0 bash install-native.sh
```

The installer does not upgrade an existing installation. Use
[Update](#update) for that.

The panel listens on `127.0.0.1:8080` only. Connect from your computer through an
SSH tunnel, then open <http://localhost:8080>:

```sh
ssh -L 8080:127.0.0.1:8080 root@your-server
```

The first screen installs Caddy from its official package repository. You can
enter a domain for the panel there or later in **Settings**. Point the domain's
DNS record at the server first. Caddy then serves the panel over HTTPS.

The panel generates `/etc/caddy/Caddyfile`. Changes made to it by hand are
overwritten.

### If the installation fails

| Message | What to do |
| --- | --- |
| The operating system is not supported | Use one of the systems under [Requirements](#requirements) |
| Systemd is not running | Use a server or container that boots with systemd |
| The server blocks the systemd sandboxing | For LXC, enable nesting or ask your provider, then restart the server |
| A port is already in use | Find the program with `ss -ltnp` and remove it or move it to another port |
| Docker-based Redlaunch is present | Use another server |
| The panel did not start | Read `journalctl -u redlaunch-native` |

## Runtimes

**Runtimes** installs Bun, the .NET SDK, JDK, Python, and Go for amd64 and arm64.
Several versions can be installed side by side.

- Every download is verified against the checksum its source publishes, and a new
  build must run once before it is used.
- The panel looks for new releases once a day. It installs an update only when
  you select **Update**, stays within the same version line, and keeps the
  replaced build so that **Roll back** works. Restart programs that were already
  running to move them to the new build.
- **Make default** puts a version's commands, such as `go` or `java`, on the PATH
  through links in `/usr/local/bin`. A default Python takes precedence over the
  system's `python3` in shells. Use a virtual environment for packages.
- To use a version that is not the default, call it by its full path, for example
  `/opt/redlaunch-native/runtimes/go/1.27/current/bin/go`.

Each runtime takes between 100 MB and 1 GB of disk space.

## Applications

**Applications** has two types:

- A **service** is one program that runs in the background. It starts at boot and
  is started again when it fails.
- A **static site** is a directory of files served by Caddy, without a program of
  its own.

Each application gets a Linux user and a directory:

```text
/srv/redlaunch/applications/<name>/
  app/          uploaded files
  data/         files that must survive an upload; the service's HOME
  vars.env      variables
  secrets.env   secrets
```

- **Start command.** It runs in `app/` without a shell, so pipes, `&&`, and
  variables other than `$PORT` do not work. A command such as `bun` or `java`
  comes from the selected runtime version. Use `./name` for an uploaded program.
- **Address.** The panel assigns a port and passes it on as `PORT`. The program
  must listen on `127.0.0.1` and that port. Every program on the server can reach
  it there.
- **Variables and secrets.** Values are passed on exactly as entered. Secrets are
  never displayed again. The application can read both files but not change them.
- **Restart.** Settings, variables, and runtime updates take effect with a
  restart. The panel shows which applications need one.
- **Logs.** The **Logs** tab shows the newest 1,000 lines a service wrote to its
  standard output and error. The download contains everything that the server's
  journal still holds.
- **Isolation.** Applications cannot read each other's files or write outside
  `app/` and `data/`. If the server does not support an isolation option, the
  **Applications** page names it.
- **Static sites.** The files must be readable for every user. Names that start
  with a dot are not served, except `/.well-known/`. A `404.html` is shown for
  missing pages.

### Domains

An application can be reached only from the server until it gets a domain in its
**Domains** tab. Point the domain's DNS record to the server first; Caddy then
gets an HTTPS certificate by itself.

- **Path** limits the domain to requests below that path, so that several
  applications can share one domain. The most specific path wins.
- **Application path** replaces it before the application sees the request. With
  path `/api` and application path `/`, a request for `/api/users` arrives as
  `/users`. Set both to `/api` to keep the path.
- **Proxy settings** cover compression, security headers, body size, timeouts, and
  `Cache-Control`. A category that an application does not override uses the
  defaults in **Settings**.
- The panel's own domain cannot be shared with an application.

If Caddy does not accept a change, the previous configuration stays active.

### Deploy

The panel does not build anything. Upload the finished files, either as a zip or
over SSH. The **Deploy** tab contains everything for this, including the exact
commands.

#### Upload a zip

Select the zip on the **Deploy** tab, or as the **Initial release** when you
create an application. The panel unpacks and checks it while the current version
keeps running, then stops the application, replaces all files in `app/`, and
starts it. Static sites are replaced without an interruption.

- Files that are not in the zip are deleted from `app/`, including those the
  application wrote there. `data/`, the variables, and the secrets are kept.
- If all files are inside a single folder, such as `dist/`, its contents are
  placed directly in `app/`. Metadata added by macOS is ignored.
- If the application was running and the new version does not keep running for the
  first two seconds, the previous files are restored and started again. Later
  crashes and changes to a database are not undone, and the previous files are
  deleted after a successful start.
- A stopped application is started. If it does not keep running, the new files stay
  in place; the reason is in its **Logs** tab.
- The program in the start command is made executable, because zips created on
  Windows do not contain this information.
- A zip can have up to 512 MB, 2 GB of unpacked files, and 100,000 entries. Links
  must stay inside the zip. The server needs free space for the zip, the new, and
  the previous files.

A CI job can upload the zip to the panel's domain. It needs an API token with the
permission **Deploy and restart**, but no SSH key:

```sh
printf 'header = "Authorization: Bearer %s"' "$REDLAUNCH_TOKEN" |
  curl -sS --fail-with-body -K - -X POST -T app.zip https://panel.example.com/api/v1/applications/shop/deploy
```

The request ends when the application runs, and fails if the zip is not accepted
or the new version does not keep running. A second deployment of the same
application is rejected while one is running.

#### Upload over SSH

Use `rsync` to send only changed files, or to run commands on the server, then
restart the application:

- **SSH keys** sign in as the application's user, such as `app-shop`, without
  `sudo` rights. The private key is shown once.
- **API tokens** restart that application, or also deploy a zip to it if you select
  that permission. A token created in **Settings** works for every application.
  Tokens are shown once.

A GitHub Actions job for an application `shop`, with the private key, the known
hosts, and the token saved as secrets:

```yaml
- name: Deploy
  env:
    SSH_KEY: ${{ secrets.SHOP_SSH_KEY }}
    KNOWN_HOSTS: ${{ secrets.SHOP_KNOWN_HOSTS }}
    REDLAUNCH_TOKEN: ${{ secrets.SHOP_TOKEN }}
  run: |
    install -d -m 700 ~/.ssh
    (umask 077; printf '%s\n' "$SSH_KEY" > ~/.ssh/id_ed25519)
    printf '%s\n' "$KNOWN_HOSTS" > ~/.ssh/known_hosts
    rsync -rlpt --delete --chmod=D755,Fu=rwX,Fgo=rX ./dist/ app-shop@203.0.113.10:app/
    printf 'header = "Authorization: Bearer %s"' "$REDLAUNCH_TOKEN" |
      ssh app-shop@203.0.113.10 'curl -sS --fail-with-body -K - -X POST http://127.0.0.1:8080/api/v1/applications/shop/restart'
```

- `--delete` removes files that are no longer part of the upload. Keep everything
  the application writes in `data/`.
- The restart also starts a stopped application. It fails if the application does
  not keep running; the reason is in its **Logs** tab.
- If the panel has a domain, the job can call
  `https://<panel domain>/api/v1/applications/shop/restart` directly.
- Static sites need no restart, so they need no token for `rsync`.
- Commands run over SSH use the selected runtime, for example
  `ssh app-shop@203.0.113.10 'cd app && bun install'`. Tools keep their caches in
  `data/`, because the home directory itself is read-only.
- The application's variables are not set in SSH sessions. A migration can load
  them first: `set -a; . ~/vars.env; . ~/secrets.env; set +a`.
- The server needs `openssh-server`. If its configuration limits users with
  `AllowUsers` or `AllowGroups`, add the application's user there.
- Keys added to `~/.ssh/authorized_keys` by hand, as root, are kept. Revoking a
  key does not close sessions that are already open.

### Delete

Deleting an application removes its service, domains, SSH keys, API tokens, and
user. Its files are deleted only
if you select that; otherwise they stay in place and belong to root.

## Databases

**Databases** installs PostgreSQL, MariaDB, and MySQL from their own package
repositories. PostgreSQL can run next to either MariaDB or MySQL, but those two
exclude each other. MySQL needs an x86-64 server.

1. Under **Engines**, select a version and install it. The panel refuses if the
   server already has such an engine, or if its port is in use.
2. Create a database. Enter a new owner or an existing user. A new user's password
   is shown once; add the connection string to the application as a secret.

- **Access.** Engines accept connections from the server only. To connect from
  your computer, use the tunnel command in the database's **Connection** tab.
- **Users.** A user belongs to one engine. In MariaDB and MySQL, access to a
  database covers everything in it. In PostgreSQL it allows a user to connect and
  create schemas; the owner grants access to tables with SQL:

  ```sql
  GRANT SELECT ON ALL TABLES IN SCHEMA public TO reporting;
  ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO reporting;
  ```

- **SQL workspace.** Browse tables, run SQL, and import dumps up to 32 MiB.
  Statements have the rights of the database's owner and cannot reach other
  databases.
- **Updates.** The panel looks for new versions once a day and installs them only
  when you select **Update**. The engine restarts and open connections end. Running
  `apt-get upgrade` on the server updates the engines, too.

### Backups

Each database has a **Backups** tab for manual and scheduled backups, downloads,
and restores.

> **Backups are stored only on this server.** If you lose the server, you lose
> every backup that you did not download.

- A scheduled run deletes backups that are older than the retention period,
  including manual ones. It does so only after its own backup succeeded.
- A restore replaces the objects in the backup and keeps objects that were
  created later. Stop the applications that use the database first. In PostgreSQL
  a failed restore changes nothing. In MariaDB and MySQL, statements before the
  error stay applied.
- Backups contain no users or passwords. They are kept when you delete the
  database or remove the engine. To use them, create the same users and a
  database with the same name on the same engine; its **Backups** tab then lists
  them.

### Change the major version

**Update** stays within the installed major version. To change it:

1. Stop the applications that use the engine. Back up every database, and
   download the backups.
2. Note the databases, their owners, and the access of other users.
3. Delete the databases and remove the engine. This also deletes its users.
4. Install the new version. Create the databases and users with the same names.
5. Restore each database from its **Backups** tab.
6. Replace the passwords in the applications and restart them.

## MCP

A coding assistant can work with the server through MCP. **Settings** shows two
addresses:

| Address | Access |
| --- | --- |
| `https://<panel domain>/mcp/read` | Read settings, states, logs, and progress |
| `https://<panel domain>/mcp/manage` | Also change applications, environment files, domains, databases, and runtimes |

Add one of them to the assistant. It opens the panel in your browser, where you
sign in and approve the access:

```sh
# Claude Code: then run /mcp and choose Authenticate
claude mcp add --transport http redlaunch https://panel.example.com/mcp/read

# Codex: this starts the sign-in. To repeat it later, run
# codex mcp login redlaunch --scopes read (or manage, to match the address)
codex mcp add redlaunch --url https://panel.example.com/mcp/read
```

Without a panel domain, use the address of your SSH tunnel, such as
`http://localhost:8080/mcp/read`. The tunnel must be open while the assistant
works. A connection belongs to one address, so approve it again after you change
the domain or the tunnel port.

> **An assistant with the manage address can delete applications and databases,
> and can run any program as an application's user.** Review its actions, or use
> the read address.

- Passwords and secret values are never returned. For environment variables,
  including those in `vars.env`, assistants see only the names.
- A generated database password goes directly into a secret of an application,
  `DATABASE_URL` by default. Restart the application to use it.
- Known secret values are replaced in application logs. A secret that the
  application prints in another form, or a secret that was changed since, can
  still appear. Database engine logs are returned unchanged.
- Installing, updating, and removing a database engine, removing a runtime,
  running SQL, and updating the panel are possible only in the panel. So are SSH
  keys and API tokens.
- Changes are recorded in the panel log with the tool and the client.

A connection ends 90 days after its approval, or after 30 days without use. To
end it earlier, revoke it in **Settings**.

## Google sign-in

Password sign-in always works. To add Google sign-in, create
`/etc/redlaunch-native.env` with mode 600 and restart the panel:

```sh
GOOGLE_CLIENT_ID=your-client-id
GOOGLE_CLIENT_SECRET=your-client-secret
```

Register `https://<panel domain>/auth/google/callback` in the Google OAuth
client. Only users listed in **Settings** can sign in.

## Update

Select **Check for updates** in **Settings**, then **Update**. The panel verifies
the new program, saves a copy of its database, and restarts. Caddy keeps running.
If the new version does not answer reliably, the previous program and database
are restored.

## Operate

```sh
systemctl status redlaunch-native
journalctl -u redlaunch-native          # panel log
journalctl -u redlaunch-native-update   # last update
journalctl -u 'redlaunch-native-backup@*'   # scheduled backups
systemctl list-timers 'redlaunch-native-*'  # next scheduled backups
```

If you are locked out, reset a password. This also signs out that user's
sessions:

```sh
read -rs PASSWORD
printf '%s\n' "$PASSWORD" | redlaunch-native user-reset-password --email you@example.com --password-stdin
unset PASSWORD
```

| Path | Contents |
| --- | --- |
| `/opt/redlaunch-native/bin` | Current and previous program |
| `/opt/redlaunch-native/runtimes` | Installed runtimes |
| `/var/lib/redlaunch-native` | Panel database, session key, and the copy made before the last update |
| `/var/lib/redlaunch-native/backups` | Database backups, by engine and database |
| `/srv/redlaunch/applications` | Application files and environment files |
| `/etc/systemd/system/redlaunch-app-*.service` | Generated application services |
| `/etc/systemd/system/redlaunch-native-backup@*` | Generated backup schedules |
| `/etc/caddy/Caddyfile` | Generated proxy configuration. The panel replaces manual changes |
| `/etc/caddy/redlaunch-static.Caddyfile` | Generated configuration for static sites |
| `/etc/redlaunch-native.env` | Optional settings |

## Uninstall

This removes the panel, its data, **all database backups**, and all runtimes. Caddy and its last
configuration stay. Clear the default runtimes in the panel first, or their links
in `/usr/local/bin` remain. Applications and database engines keep running, so
delete them in the panel first as well:

```sh
systemctl disable --now redlaunch-native redlaunch-native-update
systemctl stop 'redlaunch-native-backup@*.timer'
rm -f /etc/systemd/system/redlaunch-native-backup@* /etc/systemd/system/timers.target.wants/redlaunch-native-backup@*
rm /etc/systemd/system/redlaunch-native.service /etc/systemd/system/redlaunch-native-update.service
systemctl daemon-reload
rm -r /opt/redlaunch-native /var/lib/redlaunch-native
rm -f /usr/local/bin/redlaunch-native /etc/redlaunch-native.env
```
