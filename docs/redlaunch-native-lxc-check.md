# Redlaunch Native: LXC check results

**Date:** 2026-12-28. This is phase 0 of the
[Redlaunch Native spec](redlaunch-native-spec.md).

## Test setup

All containers were unprivileged and used a Debian 13 host (kernel 6.12).

| Environment | Containers |
| --- | --- |
| Incus 6.0.4, arm64 | Debian 12 and 13, Ubuntu 24.04 and 26.04 |
| LXC 6.0.4, arm64, generated AppArmor profile, nesting on | Debian 13 |
| LXC 6.0.4, arm64, generated AppArmor profile, nesting off | Debian 12 and 13 |
| LXC 6.0.4, arm64, `lxc-container-default-cgns` profile | Debian 12 and 13 |
| Incus 6.0.4, emulated x86-64, MySQL only | Debian 12 and 13, Ubuntu 24.04 and 26.04 |

Not tested: a real Proxmox host or commercial LXC VPS, OpenVZ, cgroup v1,
reboots, public HTTPS certificates, and package upgrades.

## systemd sandboxing

Each option was compared with a control run without it. Full probes ran on
Debian 12, Debian 13, and Ubuntu 26.04. An earlier run without controls gave
matching results on Ubuntu 24.04.

| Options | Incus, or LXC with nesting | LXC without nesting | `default-cgns` profile |
| --- | --- | --- | --- |
| `ProtectSystem`, `ProtectHome`, `PrivateTmp`, `PrivateDevices`, `InaccessiblePaths` | Work | Work | Service fails with 226 |
| `ProtectProc`, `ProtectKernelTunables`, `ProtectControlGroups` | Work, see below | Debian 12: service fails with 226. Debian 13: `ProtectProc` is ignored, the others work | Service fails with 226 |
| `NoNewPrivileges`, `CapabilityBoundingSet`, `RestrictSUIDSGID`, `RestrictNamespaces` | Work, see below | Work | Work |
| `RestrictAddressFamilies`, `SystemCallFilter` | Work | Not verified | Not verified |
| `MemoryMax`, `TasksMax` | Work | Work | Work |
| `IPAddressDeny` | Ignored | Not verified | Not verified |

- **Images can switch options off.** Images from `images.linuxcontainers.org`
  contain `service.d/zzz-lxc-service.conf`, which disables `NoNewPrivileges`,
  `ProtectProc`, `ProtectKernelTunables`, and `ProtectControlGroups` for every
  service. Linking a file of the same name to `/dev/null` in one unit's drop-in
  directory restores all four for that unit.
- **An unsupported option fails in one of two ways.** It is silently ignored, or
  the service does not start.
- **Debian 13 needs nesting.** Without it, the journal, networking, and other
  system services failed at boot.

## Databases and Caddy

| Package | Result |
| --- | --- |
| PostgreSQL 18, MariaDB 11.8, Caddy | Installed and running on all four releases (arm64) |
| MySQL 8.4 | Installed and running on all four releases (x86-64) |

- Socket administration works without a password on a fresh installation of every
  engine. For MariaDB and MySQL, another local user was refused as `root`.
- PostgreSQL and MariaDB listen on localhost by default. **MySQL listens on all
  interfaces**, on ports 3306 and 33060. A `bind-address=127.0.0.1` and
  `mysqlx=OFF` file written before installation restricts it from the first start
  (tested on Debian 13 and Ubuntu 26.04).
- MariaDB's signing key is ASCII-armored but named `.pgp`. Ubuntu 26.04 rejects
  it under that name and accepts it as `.asc`. After the rejection, apt
  **installed Ubuntu's own MariaDB 11.8.6 and reported success**.
- With the `default-cgns` profile, the MariaDB and Caddy packages do not start,
  because their own units use blocked sandboxing options. Turning those options
  off fixed Caddy but not MariaDB.

## Application isolation

The planned file ownership works even with the `default-cgns` profile. One
application's user could not read another's files, secrets, or process
environment, and could not replace its own `secrets.env`. It could see other
processes' command lines, so secrets must not be passed as arguments.
`EnvironmentFile` passed `$` and `${HOME}` through literally.

## Metrics

| Metric | Result |
| --- | --- |
| Memory | Correct |
| CPU count | Correct with `limits.cpu`. A quota set with `limits.cpu.allowance` is not visible in the count |
| CPU usage | **Wrong.** `/proc/stat` showed 100% in an idle container while the host was busy. `cpu.stat` in the cgroup showed about 2% |
| Load average | Shows the host's load |
| Disk | Shows the whole host filesystem when the container has no disk quota |
