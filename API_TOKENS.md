# API tokens

> Redlaunch Native, the panel for servers without Docker, has its own
> API tokens, which restart applications. See [Deploy](docs/redlaunch-native.md#deploy).

API tokens let external automation, for example GitHub Actions, trigger a
one-off service run (such as a database migration) without SSH shell access,
Docker access, or knowledge of any secrets.

An application-scoped run token authorizes exactly one action: starting one-off runs (`docker compose
run --rm` semantics) in **one pinned application**. It cannot read
environment files, replace the configured command or entrypoint, reach other
applications, or open a shell. Per-run arguments and allowlisted environment
overrides may be supplied without changing the service definition.

Server-wide management tokens use a separate `manage` scope and authorize
application, service, environment, routing, and shared database administration.
They do not broaden existing run tokens. See the management API contract below.

## Create a token

1. Open **Settings → API tokens**.

   This list contains manually issued automation and stdio credentials only.
   Browser-approved remote MCP grants are managed separately in
   **Settings → MCP connections**; see [MCP browser sign-in](MCP.md#connect-to-your-server-with-browser-sign-in).
2. Select **Create API token**, enter a display name, pick the application (or **Server-wide management**),
   and pick an expiry (30/90/180/365 days, or never).
3. Copy the token from the one-time dialog. It is shown only there
   (`Cache-Control: no-store`) and Redlaunch stores only its SHA-256 hash.

Use the token from the external system as a `Bearer` credential:

```sh
curl --fail -X POST \
  -H "Authorization: Bearer $REDLAUNCH_RUN_TOKEN" \
  "$REDLAUNCH_URL/api/v1/applications/7/services/migrate/run"
```

The response is `202 Accepted` with a pollable job (runs execute
asynchronously so long migrations never hold the dispatch connection):

```json
{"status":"running","job_id":"...","status_url":"/api/v1/applications/7/services/migrate/run/status?id=..."}
```

Poll the status URL with the same `Authorization` header until it reports
`complete` or `failed` (failures include a sanitized `detail`). Unknown or
expired job IDs report `404`.

## Run once with parameters

`POST /api/v1/applications/{id}/services/{service}/run` accepts an optional
JSON body. An empty body, or a body without `parameters`, behaves exactly like
the original run-once call.

```sh
curl --fail --silent --show-error -X POST \
  -H "Authorization: Bearer $REDLAUNCH_RUN_TOKEN" \
  -H "Content-Type: application/json" \
  --data '{
    "parameters": {
      "args": ["--database-name", "example", "--confirm"],
      "env": {"NODE_ENV": "development"}
    }
  }' \
  "$REDLAUNCH_URL/api/v1/applications/7/services/migrate/run"
```

Arguments are appended to the service's configured command in order. They are
separate argv entries: there is no shell parsing, glob expansion, or command
substitution. Environment overrides use `docker compose run --env KEY=VALUE`
and apply only to this container. The service's configured image, command, and
entrypoint cannot be overridden, and the service definition is never modified.

The environment allowlist is deliberately small:

| Key | Purpose |
| --- | --- |
| `NODE_ENV` | Node.js runtime mode |
| `TZ` | Container time zone |
| `LANG`, `LC_ALL` | Locale |
| `LOG_LEVEL` | Application log verbosity |

Other keys are rejected, including execution-affecting variables such as
`PATH`, `LD_PRELOAD`, `LD_LIBRARY_PATH`, `NODE_OPTIONS`, `BASH_ENV`, `ENV`,
`PYTHONPATH`, `RUBYOPT`, and `PERL5OPT`. Never put secrets in run parameters:
arguments and environment values may be visible in host process listings. Put
credentials in `secrets.env` instead.

Limits:

- Up to 64 arguments, 4 KiB each, 64 KiB total.
- Up to 16 environment entries, 4 KiB per value, 32 KiB total.
- Arguments and values cannot contain NUL, carriage return, newline, or other
  control characters.
- The HTTP request body is limited to 64 KiB; unknown JSON fields are rejected.

A completed status response includes the captured result:

```json
{
  "status": "complete",
  "exit_code": 0,
  "output": {
    "stdout": "migration complete\n",
    "stderr": "",
    "truncated": false
  }
}
```

A failed run keeps the real exit code and captured output and adds a sanitized
failure summary:

```json
{
  "status": "failed",
  "exit_code": 1,
  "output": {
    "stdout": "starting migration\n",
    "stderr": "relation does not exist\n",
    "truncated": false
  },
  "detail": "migration failed: relation does not exist"
}
```

Captured output is stripped of terminal escape sequences, has invalid UTF-8
replaced, and is redacted against the managed secrets files and sensitive
`KEY=value` patterns. At most 64 KiB per stream (128 KiB total) is retained;
`truncated` reports when output was dropped. Output lives only in process
memory for the existing one-hour job retention window and is not written to
SQLite. Jobs and their output disappear when Redlaunch restarts.

The UI exposes the same workflow as **Run with parameters…** on the service
page and in the service actions menu. It requires explicit confirmation,
supports argument reordering, and previews the effective command. See the
[one-off run reference](REFERENCE.md) for the complete validation and output
contract.

## Example: Drizzle migration from GitHub Actions

```yaml
name: Migrate DB

on:
  workflow_dispatch:

permissions:
  contents: read

concurrency:
  group: migrate-talenthunt
  cancel-in-progress: false

jobs:
  migrate:
    runs-on: ubuntu-latest
    env:
      REDLAUNCH_URL: ${{ vars.REDLAUNCH_URL }}
      APPLICATION_ID: "7"
      SERVICE_NAME: migrate
    steps:
      - name: Dispatch migration run
        id: dispatch
        shell: bash
        env:
          REDLAUNCH_RUN_TOKEN: ${{ secrets.REDLAUNCH_RUN_TOKEN }}
        run: |
          set -euo pipefail
          response=$(curl --fail --silent --show-error --max-time 30 -X POST \
            -H "Authorization: Bearer $REDLAUNCH_RUN_TOKEN" \
            "$REDLAUNCH_URL/api/v1/applications/$APPLICATION_ID/services/$SERVICE_NAME/run")
          echo "$response"
          status_url=$(printf '%s' "$response" | python3 -c 'import json,sys; print(json.load(sys.stdin)["status_url"])')
          echo "status_url=$status_url" >> "$GITHUB_OUTPUT"

      - name: Wait for migration to finish
        shell: bash
        env:
          REDLAUNCH_RUN_TOKEN: ${{ secrets.REDLAUNCH_RUN_TOKEN }}
        run: |
          set -euo pipefail
          for _ in $(seq 1 60); do
            response=$(curl --fail --silent --show-error --max-time 30 \
              -H "Authorization: Bearer $REDLAUNCH_RUN_TOKEN" \
              "$REDLAUNCH_URL${{ steps.dispatch.outputs.status_url }}")
            echo "$response"
            status=$(printf '%s' "$response" | python3 -c 'import json,sys; print(json.load(sys.stdin)["status"])')
            case "$status" in
              complete) exit 0 ;;
              failed) exit 1 ;;
            esac
            sleep 10
          done
          echo "migration did not finish in time" >&2
          exit 1
```

Notes:

- Never pass `-v`/`--verbose` to curl with the token header, and never echo
  the token: GitHub masks `secrets.*` values, but only when they appear
  verbatim.
- The `concurrency` group keeps manual dispatches from queueing duplicate
  runs. Redlaunch additionally serializes runs per application and returns
  the already-running job when a duplicate dispatch arrives.
- Keep the migration idempotent (Drizzle `migrate` is journal-based), since a
  retried workflow dispatches again.

## Reachability

The API is served by the management interface, which binds to loopback by
default. GitHub Actions can reach it via either supported path:

- **Managed HTTPS (recommended):** publish Redlaunch through the managed Caddy
  proxy (Settings → Domains, `MANAGEMENT_ACCESS_MODE=managed-https`) and use
  `https://redlaunch.example.com` as `REDLAUNCH_URL`. The token always travels
  over TLS.
- **SSH tunnel:** forward the loopback port with an existing Settings SSH key
  (`ssh -f -N -L 8080:127.0.0.1:8080 redlaunch@server`) and use
  `http://127.0.0.1:8080` as `REDLAUNCH_URL`. The SSH key only provides
  transport here; the Bearer token remains the authorization.

Do not expose the management port to the network without TLS: Bearer tokens
sent over plain HTTP can be intercepted.

## Rotation and revocation

- Prefer the shortest expiry the automation tolerates. Rotate by creating a
  replacement token, updating the external secret, then revoking the old
  token. Overlapping validity avoids downtime.
- **Revoke token** on the Settings tab deletes the token immediately:
  authentication looks the token hash up on every request, so there is no
  grace period or cache to wait out. Remove the value from the external
  system separately.
- Expired tokens are rejected with an explicit "expired" error so CI failures
  point at rotation instead of Redlaunch itself.
- Token use is logged with the token ID and prefix (`rlr_…`), application,
  service, and result. Token values and hashes are never logged.

## Status codes

| Code | Meaning |
| --- | --- |
| `202` | Run dispatched (or the already-running job for a duplicate dispatch); poll `status_url`. |
| `200` | Job status (`running`, `complete`, or `failed` with captured output and sanitized `detail`). |
| `400` | Invalid application ID, service name, JSON body, or run parameters. |
| `401` | Missing, unknown, malformed, or expired token. |
| `403` | Valid token, but not scoped to this application. |
| `404` | Unknown application, service, or job ID. |
| `503` | The operation system is busy; retry shortly. |

## Management API

Use a separate **Server-wide management** token as `REDLAUNCH_MANAGEMENT_TOKEN`.
Tokens are created and revoked through the authenticated Settings page; the
management API cannot mint tokens. Storage, expiry, and immediate revocation
use the same hashed-token service as run tokens. Management tokens have no
application reference and survive application deletion.

`POST /api/v1/management/<operation>` accepts a JSON object whose fields match
the MCP tool arguments in [the management tool catalog](MCP.md#server-wide-management).
This is a fixed operation API: even read operations use POST. Send `{}` when
an operation takes no arguments. Unknown, extra, missing, null, mistyped, and
oversized arguments are rejected. Maximum request body size is 1 MiB.

```sh
curl --fail --silent --show-error \
  -H "Authorization: Bearer $REDLAUNCH_MANAGEMENT_TOKEN" \
  -H "Content-Type: application/json" \
  --data '{"name":"Example","folder_name":"example"}' \
  "$REDLAUNCH_URL/api/v1/management/create_application"
```

Reads return `200` with `{"status":"complete","result":...}`. Mutations return
`202` with `{"status":"running","job_id":"..."}` and run asynchronously. Poll
`GET /api/v1/management/jobs/<job_id>` using a management Bearer token. Any valid
management token can poll a server-wide management job. Completion returns
`status: complete` and a sanitized `result`; failure returns `status: failed`
and a generic error. A failed one-off run also includes its redacted captured
result so operators can diagnose it. HTTP failures never include upstream
Docker output, credentials, or environment values. Inspect resource state before
retrying a failed or lost mutation. Management dispatches have no automatic
retry or duplicate-job reuse.

`401` means missing, invalid, revoked, or expired authentication; `403` means
the credential is not a server-wide management token. `400` rejects invalid
request arguments; `404` means an unknown operation/job or missing resource on
a read. Read failures otherwise return `500`; mutation failures appear in the
job. `503` means worker or retained-job capacity is full. Requests and responses
use `Cache-Control: no-store`. Browser session cookies do not authenticate
machine requests, and machine requests do not require browser CSRF cookies.
The Settings token creation form still requires session authentication and CSRF.

`service_action` with `action: "run"` accepts the same optional `parameters`
object as the application run endpoint:

```sh
curl --fail --silent --show-error \
  -H "Authorization: Bearer $REDLAUNCH_MANAGEMENT_TOKEN" \
  -H "Content-Type: application/json" \
  --data '{
    "application_id": 7,
    "service_name": "migrate",
    "action": "run",
    "parameters": {
      "args": ["--database-name", "example", "--confirm"],
      "env": {"NODE_ENV": "development"}
    }
  }' \
  "$REDLAUNCH_URL/api/v1/management/service_action"
```

The completed job result is the captured `OneOffRunResult` with `exit_code`,
`stdout`, `stderr`, `truncated`, and `duration`. Parameters are rejected for
`start`, `stop`, and `restart`.

See [MCP management](MCP.md#server-wide-management) for supported operations,
configuration schemas, secret handling, job lifetimes, and database ownership.

## References

- [GitHub Actions variables](https://docs.github.com/en/actions/concepts/workflows-and-actions/variables)
- [Using secrets in GitHub Actions](https://docs.github.com/en/actions/how-tos/write-workflows/choose-what-workflows-do/use-secrets)
