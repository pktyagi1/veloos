# VeloOS release notes

## VeloOS 1.0.1

This maintenance release fixes the web console's container detail view when
the container has no storage mappings. The API can represent an empty mapping
list as `null`; the console now displays "No storage mappings." instead of
throwing an error that leaves detail panels blank and action buttons stale.

There are no data-format or runtime behavior changes. Existing 1.0.0
installations can follow the README's upgrade procedure. Platform requirements
and the 1.0.0 qualification baseline below are unchanged.

## VeloOS 1.0.0

VeloOS 1.0.0 is the first general-availability release of the single-host
edition: one Linux host, managed through a web console, a REST API and the
`veloctl` command-line client, with containerd as the container runtime.

## Highlights

- Containers with VM-style power operations, restart policies
  (`no`, `on-failure`, `always`, `unless-stopped`), memory/CPU/process limits,
  environment settings, logs with rotation, and interactive exec and console
  terminals.
- Built-in virtual-switch networking with no CNI plugins and no `ip`, `nft` or
  `iptables` programs: NAT networks with DNS and published ports, LAN networks
  (`macvlan`/`ipvlan`, optional 802.1Q VLAN), static or pooled IPv4 addresses
  and isolation between networks.
- Persistent storage: sparse ext4 managed volumes that can grow, and host-folder
  mappings (read-only by default).
- Works alongside ufw, firewalld and Docker: VeloOS restores its
  compatibility rules within about 15 seconds after another firewall reloads.
- SELinux: per-container `container_t` labels with private MCS categories,
  and explicit `private`/`shared` relabeling for storage mappings.
- Single administrator with Argon2id password hashing, expiring sessions,
  session revocation, login rate limiting, CSRF and same-origin checks,
  optional HTTPS, and a synced audit file.
- Crash safety: `velod` recovers interrupted container, network and volume
  operations after a crash or power cut. Running containers keep running while
  `velod` is stopped or upgraded.

## Supported platforms

| Component | Supported |
|---|---|
| Architecture | x86_64 (`amd64`) only |
| containerd | 2.1.0 or newer (tested: 2.1.0 and 2.2.1) |
| runc | tested: 1.3.4 |
| Kernel | nftables (`nf_tables`, Linux 5.2 or newer); cgroup v2 (qualified; cgroup v1 gets a `velod check` warning) |
| Init system | systemd, or OpenRC with `supervise-daemon` |

Qualified distributions, all x86_64:

| Distribution | Package | Host firewall tested | SELinux enforcing tested |
|---|---|---|---|
| Ubuntu 24.04 | `.deb` | ufw | — |
| Ubuntu 22.04 | `.deb` | ufw | — |
| Debian 13 | `.deb` | ufw | — |
| Debian 12 | `.deb` | ufw | — |
| Rocky Linux 9 | `.rpm` | firewalld | yes |
| AlmaLinux 9 | `.rpm` | firewalld | yes |
| Fedora 45 | `.rpm` | firewalld | yes |
| openSUSE Tumbleweed | `.rpm` | firewalld | yes |
| Arch Linux | tarball | — | — |
| Alpine 3.22 (OpenRC) | tarball | — | — |

ARM64 is not supported in 1.x; `packaging/build-release.sh` refuses to build
it. On enforcing SELinux hosts, install the distribution's
`container-selinux` policy package.

## Qualified limits

Workload: 50 containers on one host with 2 vCPUs and 2 GiB of memory,
three of them writing to managed volumes with `fsync` continuously, ran for a
2-hour soak on Debian 12 and Alpine 3.22. No operation failed, velod did not
restart, and velod's memory and open files did not grow beyond the gates
(median PSS 30–33 MiB, 113 open files throughout). Host used memory was about
650–680 MiB.

p95 latency during the soak:

- list, inspect, exec, host info and console reads: at most 430 ms (gate:
  below 1 s).
- Container restart: 1.6 s.
- Container delete: 0.5 s.
- Creating and starting a container: 2.65 s. Five of 407 creations took
  7–12 s; there is no gate for creation.

With no API activity, neither velod nor containerd wrote anything to storage
in 10 minutes.

Idle memory, measured on Debian 12 in a 1-GiB guest with containerd's default
configuration: containerd + velod 84.3 MiB at containerd 2.1.0 and 88.4 MiB at
2.2.1 (gate: below 90 MiB; containerd's share varied by about 5 MiB between
runs); velod 27.9 MiB with no workload and at most 30.2 MiB with ten idle
containers (gate: below 40 MiB); about 6.5 MiB per container for its
containerd shim. Disabling containerd's unused CRI plugins saves about 13 MiB
more (see the README's **Prerequisites**).

The full evidence, with links to every test log, is in the README section
**Release qualification (1.0.0)**.

## Artifacts

- `veloos-1.0.0-linux-amd64.tar.gz`: static binaries and `install.sh`
  (systemd or OpenRC)
- `veloos_1.0.0_amd64.deb`
- `veloos-1.0.0-1.el9.x86_64.rpm` (also used on Fedora and openSUSE)
- `SHA256SUMS`

Every artifact includes `LICENSE` (Apache-2.0), `NOTICE` and
`THIRD_PARTY_NOTICES` (license texts of the Go standard library and the 50 Go
modules linked into the binaries). The Debian package installs them in
`/usr/share/doc/veloos/`, plus a combined `copyright` file there that minimized
images keep; the RPM installs them in `/usr/share/licenses/veloos/`.

Verify the downloads before installing them:

```sh
sha256sum --ignore-missing -c SHA256SUMS
```

## Installing and upgrading

Follow **Install as a system service** in the README. Package installation does
not create the administrator or start the service; run `velod init` first.

To upgrade, follow the README's **Upgrade** section: stop `velod`, back up the
data directory, install the new package (or run the new tarball's
`install.sh`) with the same data directory, and start `velod` again. Running
containers keep running while `velod` is stopped. The
**Rollback** section describes going back to the previous package with the
same data directory. Both procedures were rehearsed on deb, rpm and tarball
installs between 1.0.0 and a development build packaged as 0.9.0 (there is no
earlier public release).

## Changes found during qualification

- An interrupted volume creation no longer leaves an unrecorded image file that
  blocks re-creating the volume.
- An interrupted container deletion no longer leaves a container that cannot
  start: containerd removes the snapshot before the container record, so
  `velod` now marks the container first and finishes marked deletions when it
  starts.
- Volumes now grow while mounted, through the kernel's journaled online ext4
  growth. Killing `velod` during an offline `resize2fs` on Debian 13 had left a
  filesystem that `e2fsck -p` would not repair, and `velod` then refused to
  start. An interrupted grow is now finished when `velod` starts, and a volume
  that cannot be recovered is reported as recovery-required instead of
  stopping `velod`.
- On OpenRC hosts, the tarball installer refreshes OpenRC's dependency cache
  (`rc-update -u`), so `velod` starts after a reboot.
- When firewalld, ufw or Docker reloads or restarts, VeloOS now restores its
  compatibility rules within about 15 seconds (at most 12 s measured with
  firewalld and 8 s with ufw) instead of waiting for its one-minute check.

## Known limitations

- Single host only: no clustering, scheduling or HA.
- Container networks are IPv4 only.
- No Docker Compose or Kubernetes API compatibility.
- One administrator account; no roles or RBAC.
- Sessions live in memory, so a `velod` restart requires signing in again.
- Restart policies are applied by `velod` and pause while it is stopped.
- Container logs rotate periodically, not under a hard quota.
- Host firewalls other than ufw and firewalld are not qualified. With
  legacy (non-nftables) iptables, compatibility rules are restored only by the
  one-minute check.

See **Current limitations** in the README for details.
