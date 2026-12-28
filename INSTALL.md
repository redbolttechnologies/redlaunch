# Installing Redlaunch

Use the install script to set up Redlaunch on an Ubuntu or Debian VPS. It
asks for your login settings, builds the application, and starts it with
Docker Compose.

## Server without Docker

This guide is about Redlaunch for Docker Compose. For a VPS or LXC container
without Docker, install Redlaunch Native instead. It needs none of the steps or
dependencies below. It runs on Debian 12 or 13, or Ubuntu 24.04 or 26.04, with
systemd and ports 80, 443, and 8080 free. An LXC container also needs nesting
enabled. Use a server of its own: the two panels cannot share one.

Run these commands as root:

```sh
apt-get install -y curl
curl -fsSLO https://raw.githubusercontent.com/redbolttechnologies/redlaunch/master/install-native.sh
bash install-native.sh
```

The installer asks for your first user's email address and password. Then open an
SSH tunnel from your computer and visit <http://localhost:8080> to finish the
setup:

```sh
ssh -L 8080:127.0.0.1:8080 root@your-server
```

The [Redlaunch Native guide](docs/redlaunch-native.md#install) covers the
requirements, the first-run setup, updates, and uninstalling.

## Before you start

You need:

- A supported 64-bit Ubuntu or Debian server and an SSH account with `sudo`
  access.
- Docker Engine with the Docker Compose plugin, running and accessible to
  your SSH user.
- The host tools listed in [Installing dependencies](DEPENDENCIES.md).
- Optionally, a Google OAuth client and an authorized Google email address
  if you want Google sign-in (see the next section).

The installer does **not** install Docker or these host tools. Follow
[Installing dependencies](DEPENDENCIES.md) before you continue.
Scheduled PostgreSQL backups also require `systemd` on the host.

Redlaunch has host-level access through Docker. Allow only trusted
administrators to sign in. By default, its web interface is available only
through an SSH tunnel; you do not need to expose port 8080 publicly.

## 1. Choose your login method

Email/password login is the default. The installer asks for your first user’s
email address and a confirmed password containing 8–128 characters.
Spaces, passphrases and special characters are supported; there are no
uppercase, number, symbol or common-password requirements. Passwords are
stored only as salted Argon2id hashes in SQLite.

You can skip Google configuration entirely. To additionally enable Google
sign-in, create an OAuth client before running the installer:

1. Open the [Google Cloud Console](https://console.cloud.google.com/apis/credentials)
   and select or create a project.
2. Complete the consent-screen setup if prompted. If the app is in **Testing**
   status, add your Google account as a test user.
3. Under **Google Auth Platform → Clients**, create a **Web application** client.
4. Add this exact **Authorized redirect URI**:

   ```text
   http://localhost:8080/auth/google/callback
   ```

5. Save the **Client ID** and **Client Secret** for the installer.

Use the localhost callback even when installing on a remote server: the SSH
tunnel in step 3 lets your browser reach Redlaunch at that address.
Keep the client secret private.

## 2. Run the installer

Connect to the VPS over SSH. Run these commands as the user who should own the
Redlaunch files:

```sh
wget https://raw.githubusercontent.com/redbolttechnologies/redlaunch/master/install.sh
bash install.sh
```

The installer asks for:

| Prompt | What to enter |
| --- | --- |
| Installation directory | Press Enter for `/opt/redlaunch`, or enter another absolute path that does not already exist. |
| First user email address | Enter a valid email address. Email addresses are case-insensitive. |
| Password / Confirm password | Choose an 8–128 character password. Both inputs are hidden. |
| Enable Google sign-in? | Press Enter for no; answer yes to enter the optional Google settings below. |
| Google Client ID | The client ID from step 1. |
| Google Client Secret | The client secret from step 1. Input is hidden. |

The installer clones Redlaunch and runs `make setup`. Setup creates private
configuration files and a random session signing secret, prepares the dedicated
`redlaunch` SSH user, creates your local login in SQLite, and builds and starts
Redlaunch. If Google sign-in is enabled, the same email automatically works
with Google. It uses `sudo`
for host changes; the checkout belongs to the invoking user.

It also creates the persistent Docker volume `redlaunch_app-data` for
Redlaunch's SQLite database. Keep this volume and the installation's `.env`,
`vars.env`, and `secrets.env` files: they contain data or credentials. Never
commit them to Git or include them in a public issue.

The installer refuses to overwrite an existing installation directory, and
setup refuses to overwrite an existing `.env` file. To update an existing
installation, use [Updating Redlaunch](#updating-redlaunch).

## 3. Open Redlaunch

On **your computer**, open an SSH tunnel to the VPS:

```sh
ssh -N -L 8080:127.0.0.1:8080 your-user@your-server
```

Replace `your-user` and `your-server` with your SSH login and server address.
Keep the command running, then open <http://localhost:8080> in your browser.
Sign in with the email and password you entered during installation, or
use Google if you enabled it.

### Complete first-run setup

On the **Set up your server** screen:

- Select **Reverse proxy — Caddy** to publish applications on domains.
- Select **Docker Registry** to store application images locally at
  `localhost:5000`. You can skip it if you use another registry.
- Click **Complete setup** and wait for it to finish.

Both components are optional. Setup prepares the shared `redlaunch-common`
network even if you select neither.

To publish applications with Caddy, point their DNS records to the VPS and
allow incoming TCP ports 80 and 443. UDP port 443 is optional for HTTP/3.
The local registry stays bound to loopback. Docker-published ports can bypass
some host firewall rules; see
[Docker's firewall guidance](https://docs.docker.com/engine/install/ubuntu/#firewall-limitations).

## 4. Create your first application

### Create an application

Open **Applications → Create application** and enter a name. The generated
folder name must be a single directory name, without `/`.

### Create services

Open the application and choose **Services → Create service** to add an
application container, PostgreSQL, Redis, or a service from the catalog.
Add ordinary settings on the **Variables** tab and credentials on the
**Secrets** tab. Start the service when its image and configuration are ready.

### Add one or more domains

To publish a service through Caddy, add its hostname on the **Domains** tab,
then use **Manage routing** to select the service and its container port.

Managed files live inside the installation's `projects` directory:

```text
projects/
├── applications/
│   └── my-app/
│       ├── compose.yml
│       ├── vars.env
│       └── secrets.env
└── core/
    ├── proxy/
    └── registry/
```

For deployment examples, see [Recipes](RECIPES.md). Open **Help** in Redlaunch
for the full how-to guides, or see [README.md](README.md) for configuration
options and application features.

## Publish Redlaunch over HTTPS

You can keep using the SSH tunnel. If you want a public management hostname,
first install Caddy through the server setup above, then:

1. Point a hostname such as `redlaunch.example.com` to the VPS and make TCP
   ports 80 and 443 reachable.
2. While signed in through the tunnel, open **Settings → Public access** and
   add the hostname, without a scheme or path.
3. If Google sign-in is enabled, add its exact callback URI to the same OAuth client:

   ```text
   https://redlaunch.example.com/auth/google/callback
   ```

4. Make sure Caddy can reach Redlaunch's existing management port. For the
   standard host-gateway setup, set this in the installation's `.env` if needed:

   ```text
   APP_BIND_ADDRESS='0.0.0.0'
   ```

   Apply any port-binding change from the installation directory:

   ```sh
   docker compose up -d
   ```

5. Open **Settings → Domains → Management access mode**. Select **Managed HTTPS**,
   confirm that you can reconnect through HTTPS or your SSH tunnel, and choose
   **Save and restart**. The UI changes only `MANAGEMENT_ACCESS_MODE` in the
   installation's `.env`, validates Compose, and queues recreation of the
   Redlaunch container without pulling code or rebuilding the image. Wait a
   moment, refresh Settings, and check that **Running mode** is **Managed HTTPS**.

Then open your HTTPS URL. Managed HTTPS enables secure authentication cookies
and public OAuth MCP discovery. Adding a domain alone does not enable this mode.
Restrict direct access to port 8080 with firewall rules that account for
Docker's published ports; Caddy must be able to reach the manager through the
host gateway.

The UI does not change port bindings, firewall rules, Caddy domains, or
`AUTH_COOKIE_SECURE`. An explicitly configured `AUTH_COOKIE_SECURE=true` still
enables secure-cookie/HTTPS behavior when the selected mode is SSH-only.
SSH-only is a startup mode, not a firewall or a command to remove public routing.

The UI restart requires the standard Compose `app` service and a regular,
writable installation `.env` with unique single-line assignments. Unsupported
multiline or duplicate entries are rejected rather than rewritten. Restart-helper
files live under `PROJECTS_ROOT/core/manager-restart/`, with separate empty
`vars.env` and `secrets.env`. Known validation/launch failures restore the original
configuration unless it was edited concurrently. If the helper's launch status
cannot be confirmed, the saved setting is retained and the server logs explain
that manual inspection is required. A queued restart is not proof it completed;
if Redlaunch does not return, inspect `docker compose ps` and
`docker logs redbolt-redlaunch-updater` from the host before retrying.

For installations where the restart service is unavailable, set
`MANAGEMENT_ACCESS_MODE=managed-https` in `.env` and run `docker compose up -d`
manually instead.

For Google sign-in, keep the localhost callback registered and
`GOOGLE_REDIRECT_URL` as the local fallback. Redlaunch automatically uses the HTTPS callback when login starts
at a configured public hostname. Installing Caddy alone does not publish the
management interface; you must configure **Public access** too.

If you use an external HTTPS proxy instead of Redlaunch's Public access
setting, enable secure cookies with `AUTH_COOKIE_SECURE=true`. If Google
sign-in is enabled, also set `GOOGLE_REDIRECT_URL` to that proxy's callback URL.

## Updating Redlaunch

Use **Settings → Software update** in the web interface. Redlaunch checks the
latest stable GitHub Release, downloads and verifies the matching prebuilt
image, and recreates only the manager container. No compilation runs on the
VPS. Refresh the page after the restart.

For a manual source-build update, from the installation directory run:

```sh
cd /opt/redlaunch
make update
```

Replace `/opt/redlaunch` if you chose another directory. `make update` remains
an operator fallback and is not used by the Settings update button.

Older installations that do not have the release updater yet can bootstrap from
the latest release without building:

```sh
gunzip -c redlaunch-image-linux-amd64.tar.gz | docker load
docker tag redlaunch:v1.0.0 redlaunch:local
cd /opt/redlaunch
git pull --ff-only
docker compose up -d --no-build --pull never --no-deps --force-recreate app
```

Tagged releases include Linux amd64 and arm64 binaries, amd64 and arm64
container images, a release manifest, image identity metadata, and
`SHA256SUMS`. See [Prebuilt release artifacts](README.md#prebuilt-release-artifacts)
for the complete list and custom `REDLAUNCH_IMAGE` handling.

The Settings updater requires outbound HTTPS access to `api.github.com` and the
GitHub release asset hosts. It uses the public GitHub API without a token, so
checks are cached and may be rate-limited. A development build does not offer
release-based updates. The updater verifies the release manifest, image
checksum, image identity, deployment contract, and the running server's
`/healthz` version before recording success.

Back up your data before an update that changes managed resources, and follow
any release-specific migration instructions. Older installations that lack the
Settings SSH keys setup need the one-time host configuration in
[SSH_KEYS.md](SSH_KEYS.md).

## Local users and password recovery

Use **Settings → Users** to list users, create users with an email and password,
change passwords, and delete users after confirmation. The last user cannot be
deleted. Every user has administrator access. Google sign-in, when configured,
automatically accepts the verified Google email matching a listed user. There
is no public registration or email-based password recovery.

Upgrades preserve Google-only accounts; use **Change password** to add a password
to one. Existing username accounts can still sign in with their username and
password until you use **Set email** in Settings. Assigning an email preserves
the password and replaces username login. Google users must sign in again after
upgrading to the shared user model.

Keep SSH access for recovery. To create a user from the installation directory
in Bash (replace the example email):

```bash
read -r -s -p 'New password: ' password; printf '\n'
printf '%s\n' "$password" | docker compose run --rm --no-TTY app auth-create-user --email admin@example.com --password-stdin
unset password
```

To reset an existing user's password, replace `auth-create-user` with
`auth-reset-password`. Password changes and assigning an email invalidate all
previously issued sessions for that account, including Google sessions. Deleting
a user also revokes their access immediately. Creation refuses to overwrite an
existing email; reset refuses to create a missing user. Both commands use the
same 8–128 character policy and accept the password only through stdin.

The SQLite database is restricted to its owner's read/write access. Protect the
data volume and database backups: password hashes are sensitive. Login attempts
are limited in memory to five per email (or legacy username) and twenty per connection IP per
minute, with at most two concurrent password verifications. These limits reset
on restart. Behind a proxy, connection-IP limits are shared; forwarded headers
are not trusted. Account limits still apply independently.

To enable Google later, set both `GOOGLE_CLIENT_ID` and `GOOGLE_CLIENT_SECRET`
in `.env` and recreate the app using
`docker compose up -d`. Omitting both client parameters disables Google;
providing only one is a configuration error. Local login continues to work.

## Troubleshooting

Run the following commands on the VPS from your installation directory unless
stated otherwise. Avoid sharing configuration files or logs containing secrets.

### Missing host tools or Docker

Follow [Installing dependencies](DEPENDENCIES.md) to install the host tools,
Docker Engine, and the Compose plugin, and to grant your SSH user access to
Docker. Once `docker info` and `docker compose version` succeed, run the
installer.

### Manual installation if the installer fails

Use this fallback only when the install script cannot complete. After preparing
the prerequisites (and optionally Google credentials), clone into a directory owned by
your SSH user:

```sh
git clone https://github.com/redbolttechnologies/redlaunch.git "$HOME/redlaunch"
cd "$HOME/redlaunch"
make setup
```

This runs the same setup as the installer. Continue with
[Open Redlaunch](#3-open-redlaunch) when it finishes.

If the installer already cloned the repository but setup failed, fix the
reported problem and use that existing checkout. If `.env` exists, do not
rerun `make setup` or delete it blindly. Setup may already have completed some
host changes. Preserve the configuration, confirm the SSH-user setup in
[SSH_KEYS.md](SSH_KEYS.md), then complete the remaining steps:

```sh
docker volume create redlaunch_app-data
docker compose build app
read -r -s -p 'Password: ' password; printf '\n'
printf '%s\n' "$password" | docker compose run --rm --no-TTY app auth-create-user --email admin@example.com --password-stdin
unset password
docker compose up -d
```

If the local user already exists, do not create it again; proceed to startup
or use `auth-reset-password`. Google sign-in automatically uses the same email.
These commands preserve the existing configuration and database volume.

### Redlaunch does not start or the browser cannot connect

Check the containers and recent application logs:

```sh
docker compose ps
docker compose logs --tail=100 app
```

Check that the SSH tunnel is still running and that you are opening
`http://localhost:8080` on your computer. If you changed `APP_PORT`, use that
port in the tunnel and update the local Google callback to match.

For custom `PROJECTS_ROOT` settings, use an absolute host path. The managed
projects directory must be mounted at the same absolute path on the host and
inside Redlaunch so Docker can find bind-mounted configuration files.

### Google login fails

- **`redirect_uri_mismatch`**: the Google client's redirect URI must match the
  callback exactly, including scheme, hostname, port, and path. There is no
  trailing slash. Register the local callback and each public hostname's HTTPS
  callback that you use.
- **Account not authorized**: sign in with the email entered during setup. If
  the Google app is in Testing status, also add that account as a test user.
  To authorize another trusted account, run:

  ```sh
  docker compose exec app redlaunch auth-add-email --email you@example.com
  ```

### Caddy cannot route traffic

Confirm Caddy is installed, the hostname resolves to the VPS, ports 80 and 443
are reachable, and the target service is running. For the management interface,
also check **Settings → Public access** and the managed HTTPS settings above.

If Caddy reports a bind-mount error for its `Caddyfile`, check the shared
projects path described above and recreate the manager after correcting it:

```sh
docker compose up -d --build
```

Then retry starting the proxy through Redlaunch.

### Scheduled backups are unavailable

The bundled deployment controls host systemd through `/usr/bin/dbus-send`.
Check that `docker-compose.yml` sets `SYSTEMD_BINARY` to that path and mounts
`/etc/systemd/system`, `/run/systemd/system`, and
`/run/dbus/system_bus_socket`. After correcting the deployment, recreate it
with `docker compose up -d --build`. Do not set `SYSTEMD_BINARY=systemctl`
inside the manager container.

### Interrupted backups and deletion recovery

Retry a failed deletion through Redlaunch after fixing the reported error;
it resumes from its saved stage. Keep the SQLite database and application
folder intact until deletion finishes. Backup files are retained separately.

A crashed backup or restore may leave a service lease that expires after
30 minutes. Do not manually remove lease rows while an operation is running.

### Before a managed-resource migration

Before a release that changes Compose project names, ownership labels, volumes,
or backup configuration:

- Record the existing container labels, Compose project names, volume mappings,
  routes, and backup schedules.
- Stop the manager before backing up `redlaunch_app-data`, then restart it.
  Also copy the managed projects tree and installation settings to a private
  backup location. These backups contain credentials.
- Back up application database volumes separately; the manager volume and
  project files do not contain their database data.
- Follow the release's migration instructions before recreating resources.
  Keep the absolute projects-root path stable because it contributes to managed
  Compose project names.

Do not remove an in-use `redlaunch-common` network or use `down --volumes` as a
migration shortcut. If ownership or volume mappings are ambiguous, resolve them
before stopping or recreating resources.
