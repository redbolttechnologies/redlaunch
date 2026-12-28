# Redlaunch Native

Redlaunch Native is a control panel for one Linux VPS without Docker. It is in
development. This guide covers what works today: installation, Caddy, sign-in,
server metrics, applications, language runtimes, users, and updates. The
[spec](redlaunch-native-spec.md) describes what is planned.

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

The installer needs a published release that includes Redlaunch Native. Run it as
root:

```sh
apt-get install -y curl
curl -fsSLO https://raw.githubusercontent.com/redbolttechnologies/redlaunch/master/install-native.sh
bash install-native.sh
```

It downloads the program, verifies its checksum, checks the server, and asks for
the first user's email address and password. If a check fails, nothing is
installed. Set `REDLAUNCH_NATIVE_VERSION=vX.Y.Z` to install a specific release.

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

The panel does not build anything. Upload the finished files over SSH, then
restart the application. The **Deploy** tab contains everything for this,
including the exact commands:

- **SSH keys** sign in as the application's user, such as `app-shop`, without
  `sudo` rights. The private key is shown once.
- **API tokens** restart that application, and nothing else. A token created in
  **Settings** can restart every application. Tokens are shown once.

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
- Static sites need no restart, so they need no token.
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
| `/srv/redlaunch/applications` | Application files and environment files |
| `/etc/systemd/system/redlaunch-app-*.service` | Generated application services |
| `/etc/caddy/Caddyfile` | Generated proxy configuration. The panel replaces manual changes |
| `/etc/caddy/redlaunch-static.Caddyfile` | Generated configuration for static sites |
| `/etc/redlaunch-native.env` | Optional settings |

## Uninstall

This removes the panel, its data, and all runtimes. Caddy and its last
configuration stay. Clear the default runtimes in the panel first, or their links
in `/usr/local/bin` remain. Applications keep running, so delete them in the
panel first as well:

```sh
systemctl disable --now redlaunch-native redlaunch-native-update
rm /etc/systemd/system/redlaunch-native.service /etc/systemd/system/redlaunch-native-update.service
systemctl daemon-reload
rm -r /opt/redlaunch-native /var/lib/redlaunch-native
rm -f /usr/local/bin/redlaunch-native /etc/redlaunch-native.env
```
