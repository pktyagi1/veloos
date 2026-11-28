# VeloOS 1.0.1 — single-node container host

VeloOS manages OCI containers on one Linux host.

**Why VeloOS?** The name combines **Velocity** and **Operating System**.
Velocity is about keeping container management responsive with low memory and
CPU overhead, leaving more of the host's resources for the containers
themselves. OS reflects the host-level scope: containers, networking, and
storage managed together. VeloOS runs on Linux; it does not replace it.

Version 1.0.1 is a maintenance update to the general-availability single-host
release introduced in 1.0.0 on
x86_64; see [RELEASE_NOTES.md](./RELEASE_NOTES.md) for supported platforms and
**Release qualification** below for the evidence. Multi-host clusters, HA,
IPv6 container networking and orchestration compatibility are outside this
release.

Version 1.0.1 fixes blank container detail panels when there are no storage
mappings. The release qualification below describes the 1.0.0 baseline.

## Quick-start video

[![VeloOS quick-start video on YouTube](https://i.ytimg.com/vi/9Ss5uL1_Gic/hqdefault.jpg)](https://www.youtube.com/watch?v=9Ss5uL1_Gic)

[Watch the narrated tutorial on YouTube (2:56)](https://www.youtube.com/watch?v=9Ss5uL1_Gic),
or [download the MP4](https://github.com/pktyagi1/veloos/releases/download/v1.0.1/veloos-quickstart-v1.0.1.mp4).

The video demonstrates VeloOS 1.0.1 on Ubuntu 24.04: download and checksum
verification, package installation, administrator setup, service startup, SSH
tunnel access, and creating, inspecting, shutting down, and deleting a container.
Containerd and runc are already installed on the demo host; see
[Prerequisites](#prerequisites) before starting. The recording has English
narration (offline Piper text-to-speech, public-domain LJSpeech voice), on-screen
captions, original background music, and 1.1x playback.

## Features

- A static Go executable with an embedded web console in the familiar style of infrastructure consoles: inventory
  sidebar, list pages with toolbars, detail pages with tabs (Summary,
  Networking, Resources, Environment, Storage, Logs), a tabbed **Edit settings** dialog
  and a **Recent Tasks** panel.
- Power operations like a VM: **Power on**, **Shut down** (graceful, SIGTERM),
  **Power off** (immediate, SIGKILL; also cuts a slow shut down short) and
  **Restart**. A container that is busy shows its operation, and a second
  request for it gets `409 Conflict` instead of piling up.
- Explicit administrator setup, Argon2id password hashing, expiring server-side
  sessions, login rate limiting, same-origin checks, and CSRF protection.
- Actual Linux memory, uptime and system-load readings.
- Native containerd v2 integration for image pull, container creation, start,
  stop, deletion, inventory and recent logs.
- Per-container settings: environment variables, memory/CPU/process limits and
  a restart policy (`no`, `on-failure`, `always`, `unless-stopped`) enforced by
  a supervisor inside `velod`.
- Low-overhead container log rotation: configurable size/retention targets,
  archived recent output in the UI, and rotation-aware CLI following.
- Virtual-switch style networks, built into `velod` (no CNI plugins and no
  `nft`/`iptables` programs needed):
  - **NAT networks**: private virtual switches (Linux bridges `velo0`, `velo1`,
    ...) with outbound internet access, DNS and published ports such as `8080:80`.
  - **LAN networks** (`macvlan` or `ipvlan`): containers get an address directly
    on a physical network, optionally on an 802.1Q VLAN.
  - Automatic addresses from a pool, or a **static IP** per container.
  - **Isolation**: containers on different networks cannot reach each other.
  - Create, edit and delete networks in the console or the API.
- Persistent storage:
  - **Managed volumes** are sparse ext4 filesystem images. The configured size
    caps their virtual filesystem capacity; host disk blocks are consumed as
    data is written. Volumes can grow but not shrink, and remain after their
    containers are deleted.
  - **Host-folder mappings** attach an existing host directory. The console
    defaults them to read-only; administrators can explicitly enable writes.
    They do not have a size limit.
  - A container can map up to 16 volumes or host folders to non-overlapping
    absolute paths. Changing mappings on a running container requires a restart.
- `velod check`: a host readiness check that works on any Linux distribution.
- `veloctl`: an authenticated command-line client for every implemented API
  operation, with Docker-style lifecycle aliases and JSON output for scripts.
- A private, synced JSON-lines audit file for administrator actions.
- A fixed `veloos` namespace and an ownership label: existing containers created
  by other tools are not adopted, stopped or deleted.

There is no demo runtime or fabricated host data. If containerd is unavailable,
the console explicitly reports that failure while host metrics remain accessible.

## Prerequisites

- Linux, Go 1.24 or newer, and Node.js 22 or newer for frontend tests.
- For actual container operations: containerd v2.1 or newer, its runc shim, runc,
  and a working default snapshotter. The user running `velod` must be authorized
  to access its Unix socket and create container tasks.
- For managed volumes: root privileges, Linux loop-device support, `mkfs.ext4`,
  `resize2fs`, `mount` and `umount` (all in e2fsprogs/util-linux).
  Volumes grow while mounted, through the kernel's journaled online ext4
  growth, so an interrupted grow leaves a consistent filesystem. Volume images
  are sparse: creating or growing a volume sets its virtual capacity without
  reserving that space on the host. The host filesystem must still have enough
  room for the data actually written. If it fills, writes inside a volume can
  fail. Host-folder mappings do not need these filesystem tools, but the
  daemon still needs permission to access the selected host path.

Building and running the console do not install a runtime, require sudo, or
modify host settings. Access to a normal system containerd instance generally
requires root; do not make its socket world-writable to bypass that requirement.
Older distribution packages may provide containerd v1 rather than v2.

Install containerd and runc with your distribution's package manager. Check the
candidate version first: it must be containerd v2.1 or newer.

| Distribution | Install command |
| :--- | :--- |
| Ubuntu, Debian, Linux Mint | `sudo apt install containerd runc` |
| Fedora, RHEL, Rocky, Alma | `sudo dnf install containerd runc` |
| Arch, Manjaro | `sudo pacman -S containerd runc` |
| Alpine | `sudo apk add containerd runc` |
| openSUSE | `sudo zypper install containerd runc` |

If your distribution only ships containerd v1, use the official release
binaries from the containerd GitHub project instead.
On openSUSE Minimal-VM images, `kernel-default-base` omits the `ipvlan`
module; install `kernel-default` if you use `ipvlan` networks
(`sudo zypper install kernel-default`). `velod check` reports kernel modules
that are missing for the running kernel.
Then start containerd (`sudo systemctl enable --now containerd`, or
`rc-service containerd start` on Alpine) and run the readiness check:

```sh
sudo ./bin/velod check
```

It reports, with a fix for each problem: root privileges, the containerd
socket, nftables kernel support, Docker/ufw/firewalld (and whether the tool
needed to cooperate with them is installed), IP forwarding, cgroup v2,
managed-volume tools, kernel modules and SELinux.

Use containerd v2.1 or newer. The system socket is normally accessible only to
root; access to it provides broad control over the host, so do not make it
world-writable.

**Optional: smaller containerd on a dedicated host.** VeloOS talks to
containerd's native API and does not use its Kubernetes CRI plugins. On a host
that does not also run Kubernetes, disabling them reduced idle containerd PSS
from 55.6 MiB to 42.5 MiB (containerd 2.1.0, Debian 12, 1 GiB guest); image
pull, networking, published ports, volumes, logs and `velod check` were
unaffected. Put this in `/etc/containerd/config.toml` (or merge the
`disabled_plugins` line into an existing version 3 configuration) and restart
containerd, which also restarts `velod`:

```toml
version = 3
disabled_plugins = ["io.containerd.grpc.v1.cri", "io.containerd.cri.v1.runtime", "io.containerd.cri.v1.images", "io.containerd.podsandbox.controller.v1.podsandbox"]
```

The memory figures in **Release qualification** below use containerd's
default configuration, with these plugins enabled.

**Networking needs no extra packages.** `velod` creates bridges, veth pairs,
macvlan/ipvlan interfaces and VLAN links through the kernel's netlink
interface, hands out IP addresses itself, and writes its firewall rules
directly to the kernel's nftables subsystem (Linux 5.2 or newer with
`nf_tables`, standard on every current distribution). The `ip`, `nft` and
`iptables` programs and the CNI plugins are not used. If networking cannot be
prepared (for example `velod` is not root), `velod` still starts, logs a
warning, and only containers with network `none` can run.

**Living with other firewalls.** A `drop` in another firewall cannot be
overridden from VeloOS's own table, so `velod` asks the others to let its
`velo*` bridges through, using their own tools, like Docker does:

- Docker or ufw (iptables `FORWARD` policy `DROP`): two `ACCEPT` rules for
  `velo+` interfaces at the top of `FORWARD`, commented
  `VeloOS: allow container networks`. Needs the `iptables` program.
- firewalld: the bridges are added to the `trusted` zone (runtime only).
  Needs `firewall-cmd`.

VeloOS's isolation rules run before these, so they cannot weaken isolation.
The supervisor checks VeloOS's table every few seconds and restores it if
removed. It also listens for nftables table and chain changes made by other
tools (a firewalld reload or restart, `ufw enable`/`reload`, Docker starting)
and re-applies the firewalld and iptables compatibility rules within about
15 seconds of such a change (0-12 s measured), or every minute otherwise.
Rule-only changes do
not trigger it, and on hosts whose iptables uses the legacy (non-nftables)
backend only the one-minute check applies. Container traffic can be blocked by
the other firewall until the rules are back.
Ports published by containers are reachable even where ufw would block them
(as with Docker).

When SELinux is enabled, VeloOS assigns stable per-container process and mount
labels. Each storage mapping can opt into `selinux: private` (only that
container's MCS label) or `selinux: shared` (the shared `s0` label). Selecting a
mode recursively relabels the source on the host; those xattr changes persist
after the container stops or is deleted. Existing mappings remain unchanged,
and an enforcing host refuses to start a container whose mappings have no
explicit mode. Review ownership, backups and other users of a source before
opting in. Install the distribution's container SELinux policy when SELinux is
enabled (for example, `container-selinux` on Rocky, Fedora and openSUSE);
VeloOS reports an error if label templates are unavailable. `velod check` warns
on enforcing hosts about the policy and explicit mapping requirements. Rocky
Linux 9.9 and openSUSE Tumbleweed enforcing guests have verified process labels
and private/shared file-access behavior. One Rocky audit capture had no AVC
records; cross-distribution audit behavior still needs validation.

## Build and run for development

```sh
git clone https://github.com/pktyagi1/veloos.git
cd veloos
go mod download
make build
./bin/velod init
./bin/velod
```

`init` securely prompts for an administrator password of at least 12 characters
and asks for confirmation. It refuses to overwrite an existing account.

Open `http://127.0.0.1:8080` and sign in as `admin`.

By default, application data lives in the current user's configuration directory
under `veloos` (usually `~/.config/veloos`):

- `admin.json`: versioned password hash and salt, not a plaintext password.
- `audit.jsonl`: active administrator actions and outcomes, not passwords or log content.
  It rotates at a 10 MiB threshold into four retained archives
  (`audit.jsonl.1` is newest); one record may extend a file beyond that threshold.
- `logs/`: stdout/stderr files written by the containerd runtime shim, with
  retained snapshots (`NAME.log.1` is the newest).

For a system runtime, initialize and run as the same authorized user, using the
same private data directory. For example, **after installing and configuring
containerd yourself**, a dedicated development VM could use:

```sh
sudo ./bin/velod init -data-dir /var/lib/veloos
sudo ./bin/velod -data-dir /var/lib/veloos
```

Containerd's socket, the HTTP address and the first subnet are configurable:

```sh
./bin/velod \
  -containerd-socket /run/containerd/containerd.sock \
  -listen 127.0.0.1:8080 \
  -subnet 10.42.0.0/24
```

`-subnet` (IPv4, /16 to /28, not overlapping your LAN or VPN) is only used to
create the `default` network on first start. After that, networks are stored in
`networks.json` in the data directory and edited in the console. Legacy files
without a version remain readable; an unsupported future format is rejected
explicitly rather than interpreted as the current one.

### Install as a system service

Release artifacts include a static Linux tarball, a Debian package and an RPM
for x86_64 (`amd64`) only; 1.x releases do not ship ARM packages. The tarball
installer refuses to install binaries that cannot run on the host. It detects
systemd or OpenRC,
installs the matching service definition and reloads the init system's service
list (`systemctl daemon-reload` or `rc-update -u`); package installs provide a
systemd unit. To build artifacts from source, install `dpkg-deb`, then run:

```sh
./packaging/build-release.sh 1.0.0 ./dist
```

The output directory also gets a `SHA256SUMS` file. Verify downloaded artifacts
before installing them:

```sh
sha256sum --ignore-missing -c SHA256SUMS
```

Every artifact ships `LICENSE`, `NOTICE` and `THIRD_PARTY_NOTICES`: at the top
of the tarball, in `/usr/share/doc/veloos/` from the Debian package and in
`/usr/share/licenses/veloos/` from the RPM. The Debian package also installs
`/usr/share/doc/veloos/copyright` with all three combined, because minimized
Debian and Ubuntu images keep only the `copyright` file under
`/usr/share/doc`. `THIRD_PARTY_NOTICES` holds the
license texts of the Go standard library and every Go module linked into
`velod` and `veloctl`. `build-release.sh` generates it with
`packaging/third-party-notices.sh` (run it as
`packaging/third-party-notices.sh FILE` to regenerate it by hand). The build
fails if a linked module has no license file.

The version is embedded in both binaries: `velod version`, `veloctl version`,
`veloctl runtime` (`velod_version`) and the console's Overview page report it,
and velod logs it at startup. Binaries built with plain `go build` report
`dev`.

The script reads `/etc/os-release` to decide how to build the RPM: an
RPM-family host (RHEL, Rocky, Alma, Fedora, SUSE) uses its own `rpmbuild` and
`systemd-rpm-macros`; any other host builds it inside an AlmaLinux 9 container
with podman or docker (override with `RPM_BUILD_IMAGE`). Pass `--skip-rpm` to
produce only the tarball and `.deb`.

On Alpine/OpenRC or a Linux host without a package manager, extract the
architecture-matching tarball and run `sudo ./install.sh`. On Debian/Ubuntu,
install the `.deb` with `sudo apt install ./veloos_VERSION_amd64.deb`; on
Fedora/RHEL-family systems, install the `.rpm` with
`sudo dnf install ./veloos-VERSION-1.*.rpm`.
Package installation does not initialize credentials, enable the service or
start it. Initialize the admin account first, then enable and start the service
using the init-system commands below. Upgrading a running package restarts the
daemon; stop it first when following the backup procedure.

The service runs
`velod` as root because host networking, managed volumes and the system
containerd socket require elevated privileges. Keep the data directory private
and use the same path for initialization, service startup and backups.

First install and configure containerd using your distribution's instructions,
then verify the host and install the release binaries:

```sh
sudo ./bin/velod check
sudo install -o root -g root -m 0755 ./bin/velod /usr/bin/velod
sudo install -o root -g root -m 0755 ./bin/veloctl /usr/bin/veloctl
sudo install -d -o root -g root -m 0700 /var/lib/veloos
sudo install -o root -g root -m 0644 packaging/systemd/velod.service /usr/lib/systemd/system/velod.service
sudo systemctl daemon-reload
sudo /usr/bin/velod init -data-dir /var/lib/veloos
sudo systemctl enable --now velod
sudo systemctl status velod
```

`init` prompts for the administrator password without echoing it. Do not put
the password in a command-line argument or a world-readable file. The service
uses the local-only HTTP listener by default; configure and verify remote TLS
separately before exposing it beyond loopback. Logs are available with
`sudo journalctl -u velod`.

### Upgrade

Read the release notes first and keep the same data directory and service
flags. Running containers keep running while velod is stopped and upgraded; it
reconnects to them on start. Before upgrading, stop containers that write to
managed volumes if you want a consistent backup, then stop the daemon, flush
pending writes and back up the data directory:

```sh
if command -v systemctl >/dev/null 2>&1; then
  sudo systemctl stop velod
elif command -v rc-service >/dev/null 2>&1; then
  sudo rc-service velod stop
else
  echo "No supported service manager found" >&2
  exit 1
fi
sudo sync
sudo tar --sparse --xattrs --acls -cpf /root/veloos-backup.tar -C /var/lib veloos
```

Install the new release with the same method used originally, then start the
service and confirm the version:

```sh
# Debian/Ubuntu package
sudo dpkg -i ./veloos_1.0.1_amd64.deb
# RPM package (RHEL family, Fedora, openSUSE)
sudo rpm -Uvh ./veloos-1.0.1-1.el9.x86_64.rpm
# Tarball (Arch, Alpine, others): from the extracted new release directory
sudo ./install.sh

sudo systemctl start velod     # OpenRC: sudo rc-service velod start
velod version
veloctl runtime                # "velod_version" is the running daemon
```

The packages restart velod themselves if it is running during the upgrade; the
tarball installer never restarts it. Keep the previous release's package or
extracted tarball directory for rollback.

### Rollback

Within the 1.0.x series the data directory format does not change, so the
previous 1.0.x release can run on data used by a newer one. To roll back,
install the previous release the same way:

```sh
sudo systemctl stop velod      # OpenRC: sudo rc-service velod stop
sudo dpkg -i ./veloos_1.0.0_amd64.deb                       # Debian/Ubuntu
sudo rpm -Uvh --oldpackage ./veloos-1.0.0-1.el9.x86_64.rpm  # RPM
sudo ./install.sh              # tarball: from the previous release directory
sudo systemctl start velod     # OpenRC: sudo rc-service velod start
velod version
```

If a later release changes the data format, its release notes say so and
rolling back requires restoring the backup taken before the upgrade (see
[Backup and restore](#backup-and-restore)). Do not restore an older backup over
data modified by a newer release otherwise: containers, networks and volumes
created since the backup would be lost.

### Backup and restore

The data directory (`/var/lib/veloos`) holds the admin account, the audit log,
network definitions, managed volumes and their data, container logs and
generated per-container files. Container definitions, images and snapshots are
kept by containerd (in its `veloos` namespace under `/var/lib/containerd`) and
are not part of this backup.

Back up with the commands at the start of [Upgrade](#upgrade): stop containers
that write to managed volumes, stop velod, run `sync`, then archive the data
directory with `tar --sparse` (volume images are sparse files).

To restore on the same host, stop every VeloOS container, stop velod, unmount
the managed volumes (velod leaves them mounted while stopped so running
containers keep their data), move the current directory aside and extract the
archive:

```sh
sudo systemctl stop velod      # OpenRC: sudo rc-service velod stop
awk '$2 ~ "^/var/lib/veloos/storage/mounts/" { print $2 }' /proc/mounts | xargs -r sudo umount
sudo mv /var/lib/veloos /var/lib/veloos.before-restore
sudo tar --sparse --xattrs --acls -xpf /root/veloos-backup.tar -C /var/lib
sudo systemctl start velod     # OpenRC: sudo rc-service velod start
```

The `backup-restore` VM phase runs this procedure on every distribution in the
matrix and checks an exact file in a restored volume. Restoring onto a
different host is not covered by the tests: restore the data directory there,
then recreate the containers (for example from your App manifests with
`veloctl apply -f`); their volumes and networks are restored with the data
directory.

### Uninstall

Stop workloads from the console first. Then stop and disable the daemon and
remove the service unit and binaries:

```sh
sudo systemctl disable --now velod
sudo rm /usr/lib/systemd/system/velod.service
sudo systemctl daemon-reload
sudo rm /usr/bin/velod /usr/bin/veloctl
```

These commands intentionally leave `/var/lib/veloos` intact, including
credentials, audit records, network configuration and managed-volume data.
Back it up before any later manual removal.

### Remote HTTPS access

The default listener remains loopback-only HTTP. Binding to a non-loopback
address requires a certificate and private key, plus explicit allowed host
names. The certificate must cover every allowed host; the private-key file
must not be accessible to other users. Configure TLS termination directly in
`velod` rather than exposing the HTTP listener through a proxy:

```sh
sudo ./bin/velod \
  -listen 0.0.0.0:8443 \
  -tls-cert /etc/veloos/server-chain.pem \
  -tls-key /etc/veloos/server-key.pem \
  -allowed-hosts veloos.example.com
```

Use the DNS name in `--allowed-hosts` that clients will send in the `Host`
header. Remote requests are accepted only over HTTPS. Browsers must trust the
certificate chain. Keep the private key owner-only (for example, mode `0600`).
For a systemd installation, add the same TLS flags to the unit's `ExecStart`
with `sudo systemctl edit --full velod`, then run `sudo systemctl daemon-reload`
and `sudo systemctl restart velod`.
`veloctl` uses system certificate authorities by default;
for a private CA, provide its PEM file (certificate verification remains on):

```sh
./bin/veloctl --server https://veloos.example.com:8443 \
  --server-ca /etc/veloos/private-ca.pem login
```

`veloctl` saves the CA-file path with that server's session. Use `--server-ca`
again to select a different CA file. This exposes the API and administrator
account to the network; use a trusted network and protect the private key.
Certificate and key files are loaded at startup. After replacing them, restart
`velod` and verify the HTTPS login again; restarting clears existing sessions.

**Host changes made by networking:**

- NAT networks: `velod` creates the network's bridge (`velo0` for `default`)
  and turns on `net.ipv4.ip_forward`. Each container gets a veth pair (host end
  `veth<hash>`, container end `eth0`).
- Firewall: `velod` keeps everything in one nftables table, `ip veloos`, and
  replaces it in a single atomic transaction whenever something changes. Every
  rule has a comment saying why it exists; view it with
  `sudo nft list table ip veloos`. It contains:
  - `postrouting`: outbound NAT (masquerade) for each NAT network;
  - `prerouting`/`output` and `published`: one DNAT rule per published port,
    commented with the container name, working from other machines and from
    the host itself (including `127.0.0.1`);
  - `forward`: isolation. It drops traffic between different NAT bridges, and
    traffic from NAT bridges to the addresses of LAN networks (their pools and
    static IPs). Published ports stay reachable from every network.
- LAN isolation: LAN traffic leaves through the NIC without passing the host
  firewall, so every LAN container also gets an `ip veloos` table inside
  its own network namespace that drops traffic to and from the subnets of all
  other VeloOS networks. It is installed before the container's process starts
  and refreshed when networks change. Containers have no `CAP_NET_ADMIN`, so
  they cannot remove it.
- LAN networks with a VLAN: `velod` creates the VLAN link (for example
  `eth0.20`) marked with the alias `veloos-managed`, and deletes only links with
  that mark. An existing VLAN link you created is used but never deleted.
- IP address records live in `/run/veloos/network/ipam.json` and pinned
  network namespaces in `/run/veloos/netns`; both reset on reboot. Editing or
  deleting an unused network removes its bridge or VLAN link.
- Upgrading from a CNI-based VeloOS version: running containers keep working
  and are cleaned up correctly when stopped, and the old `inet veloos` table is
  removed. The old CNI port-forwarding rules (`CNI-HOSTPORT-*` iptables
  chains) of containers that were running during the upgrade remain until
  reboot; stop containers before upgrading to avoid that.

Only loopback addresses are accepted. Keep data directories owner-only
(`0700`) and credential files owner-only (`0600`). Noninteractive setup supports
`init -password-file /private/path`, with an owner-only file; prefer the prompt
and do not commit or leave plaintext password files behind.

## Container log retention

By default, `velod` checks logs every three seconds, keeping **three files per
container, including the active file**, with a **10 MiB target per file**
(about 30 MiB per container). Configure the daemon with:

```sh
sudo ./bin/velod -data-dir /var/lib/veloos \
  -log-max-size-mib 10 -log-files 3
```

`-log-max-size-mib` accepts 1-1024; `-log-files` accepts 2-10, including the active
file. No extra process is started per container. A small maintenance goroutine
runs independently of container lifecycle operations and slow image pulls.
Stopped containers' logs are also checked, and deleting a container removes
its active log and archives.

The shim keeps the active log open, so `velod` copies its newest configured-size
bytes into an owner-only archive, shifts older archives, then truncates the
**same inode**. The shim continues appending, including while `velod` restarts.
The UI and `veloctl logs` return the newest 64 KiB across active and archived
files. `veloctl logs -f` sends both the byte offset and a generation token;
rotation resets it to the retained tail with an explicit warning that output
may be missing or repeated. API clients following logs should return the
`generation` field with their next `offset` query.

**This is a retention target, not a hard disk quota.** A busy container can
exceed it between checks; logs grow without bounds while `velod` is stopped.
Copying temporarily needs space for another archive. Oversized files retain
only their newest configured-size bytes, and writes racing with copy/truncate
can be lost. Lowering the file count prunes excess archives on the next pass;
lowering the size target takes effect as files rotate. Use an external reliable
log collector for lossless/audit-grade output, and continue monitoring disk
space. Periodic rotation deliberately favors minimum memory over a dedicated
logger process or strict quotas.

## Command-line client (`veloctl`)

`make build` builds both `bin/velod` (the daemon) and `bin/veloctl` (the client).
The CLI calls VeloOS's HTTP API, not containerd directly. It needs no sudo;
the daemon remains responsible for authorization, validation and auditing.
The console and CLI see the same resources and enforce the same safeguards.

Start with your daemon's address, then log in using the hidden password prompt:

```sh
./bin/veloctl --server http://127.0.0.1:18080 login
./bin/veloctl whoami
./bin/veloctl ps
./bin/veloctl host info
./bin/veloctl host interfaces
./bin/veloctl runtime
```

The saved endpoint is reused. Endpoint precedence is `--server`, then
`VELOOS_SERVER`, then the saved endpoint, then `http://127.0.0.1:8080`.
Only loopback HTTP URLs with an explicit port are supported, matching the
daemon's current local-only policy. Redirects and HTTP proxies are disabled.

### Containers

```sh
./bin/veloctl volume create app-data --size-mib 256
./bin/veloctl run worker --image docker.io/library/busybox:1.37 \
  --network none --memory-mib 128 --cpus 0.5 --pids-limit 128 \
  --restart unless-stopped --env MODE=development \
  --mount type=volume,source=app-data,target=/data \
  -- sh -c 'trap "exit 0" TERM; while true; do echo hello; sleep 2 & wait $!; done'
./bin/veloctl inspect worker
./bin/veloctl logs worker
./bin/veloctl logs worker --follow
./bin/veloctl exec worker -- sh -c 'echo hello from inside'
./bin/veloctl exec -it worker -- /bin/sh
./bin/veloctl attach worker
./bin/veloctl stop worker
./bin/veloctl start worker
./bin/veloctl restart worker
./bin/veloctl kill worker
./bin/veloctl rm worker
```

`create` leaves the container stopped; `run` creates and starts it in the
background. If start fails, `run` reports the partial result and retains the
container for inspection instead of deleting it. Container arguments follow
`--`; they are passed as an argument array, not evaluated by a host shell.
`stop` is graceful, while `kill` forces shutdown. `rm` requires a stopped
container and never removes its managed volumes.

`logs --follow` reads bounded chunks by byte offset and generation. Rotation is
reported and following resumes from the retained tail (see log retention above).
`attach` follows container output only. `exec` runs a one-shot command in a
running container, caps returned output at 512 KiB, and propagates the
command's exit code. Use `exec -t` (or `exec -it`) from a local terminal for an
interactive PTY; it restores the local terminal when the session ends and
tracks terminal resizing. The console's Terminal tab provides a line-oriented
shell for basic commands; full-screen terminal programs require `veloctl`.

### Images

```sh
./bin/veloctl images
./bin/veloctl pull docker.io/library/busybox:1.37
./bin/veloctl rmi docker.io/library/busybox:1.37
./bin/veloctl image prune --force
```

Images pulled by VeloOS are labeled as managed. The CLI can list images visible
in VeloOS's containerd namespace, but removal is restricted to managed images
and refused while any container in that namespace references the image or an
alias with the same target digest, including stopped or foreign containers.
Pre-existing or foreign images remain visible but are not removable through
VeloOS. `image prune --force` explicitly removes all unused managed image
records; `--output json` returns their names in `deleted`. The authenticated,
CSRF-protected `POST /api/v1/images/prune` endpoint provides the same operation
and records an audit event. Pruning fails without deleting anything if a
container's image reference cannot be resolved. If a deletion fails after
others succeeded, the error lists the names already removed; retry after fixing
the cause. A timeout or connection loss can leave the outcome of the last
deletion uncertain; list images before retrying. Disk space reclaimed is not
reported: layers may be shared or retained by containerd leases. VeloOS serializes its own mutations during
pruning, but other tools independently modifying the same containerd namespace
are not serialized; avoid using them concurrently with prune. Docker image
management and multi-host orchestration are not implied.

For NAT networks, publish ports with `--publish 127.0.0.1:8080:80/tcp`
(repeatable). Use `--ip` for a static IPv4 address. A host-folder example is
`--mount type=host_path,source=/srv/config,target=/config,selinux=private`; it
is read-only unless `read_only=false` is explicitly supplied. Managed-volume
mappings are writable by default. On SELinux-enforcing hosts, every mapping
needs `selinux=private` or `selinux=shared`. Repeat `--mount` or `--env` for
multiple entries.

Every container setting is also available through API-shaped JSON:

```sh
./bin/veloctl container create -f container.json
./bin/veloctl container update worker -f settings.json --restart-if-needed
```

Use `-f -` to read JSON from standard input. Input must be a single JSON
object, no larger than 32 KiB; unknown fields are rejected. File-based creation
cannot be mixed with configuration flags. Container create JSON uses the
same shape documented below under networking, environment and limits, including
`id` and `image`.

**Update replaces settings; it is not a patch.** Supply the complete desired
configuration, not just the changed fields. A settings file for the example
above could contain:

```json
{
  "args": ["sh", "-c", "trap 'exit 0' TERM; while true; do echo hello; sleep 2 & wait $!; done"],
  "env": { "MODE": "development" },
  "network": "none",
  "ports": [],
  "mounts": [{ "type": "volume", "source": "app-data", "target": "/data", "read_only": false, "selinux": "private" }],
  "memory_mib": 256,
  "cpus": 0.5,
  "pids_limit": 128,
  "restart": "unless-stopped"
}
```

Do not include read-only inspection fields such as `id`, `image` or `status`
in an update file. `--restart-if-needed` permits the same restart as the
console's **Save and restart** action; without it, restart-required changes
to a running container are refused.

### App manifests

`veloctl apply -f app.yaml` deploys a small VeloOS App manifest, and
`veloctl down -f app.yaml` stops and removes its containers. This is VeloOS's
own single-host format, not a Docker Compose or Kubernetes format:

```yaml
apiVersion: veloos.io/v1
kind: App
metadata:
  name: shop
spec:
  services:
    - name: web
      image: docker.io/library/nginx:1.27
      network: default
      ports:
        - "127.0.0.1:8080:80/tcp"
      restart: unless-stopped
      memory_mib: 256
      env:
        APP_MODE: "production"
      mounts:
        - type: volume
          source: shop-data
          target: /var/lib/shop
          selinux: private
```

Create referenced managed volumes before applying. Each service becomes a
container named `APP-SERVICE` (here, `shop-web`), and the list order is the
creation and start order. Services on the same VeloOS network can use those
container names through VeloOS DNS. The manifest supports image, command
(argument array), `env`, network, static IP, published ports, storage
mounts, restart policy and resource limits. Host-folder mounts are read-only
unless `read_only: false` is explicitly set. Do not commit credentials in
manifest environment values.

Applying creates missing services, updates configuration on services already
owned by that same App, and starts stopped services. It does not remove a
service omitted from the manifest, wait for application readiness, or roll back
successful earlier services if a later service fails. The error reports which
services were already applied; re-run after addressing the failure.
Containers with the generated names that were created outside that App are
never adopted or modified.

`down` processes services in reverse manifest order and removes only containers
owned by that App. It is safe to repeat and leaves managed volumes intact;
delete volumes separately only when you intend to erase their data.

An existing service's image reference is not changed by a normal apply. To
pull its configured image again and recreate every existing service declared
in the manifest, use `veloctl apply -f app.yaml --replace`. This causes downtime;
it removes each old container before creating its replacement. Managed volume
data remains, but the old container's writable layer is discarded. If
replacement fails after deletion, the old container is not restored. Use this
option deliberately, and keep important data in persistent volumes.

### Networks and volumes

```sh
./bin/veloctl network list
./bin/veloctl network create backend --subnet 10.88.1.0/24
./bin/veloctl network inspect backend
./bin/veloctl network update backend --driver nat --subnet 10.88.2.0/24
./bin/veloctl network delete backend

./bin/veloctl volume list
./bin/veloctl volume inspect app-data
./bin/veloctl volume resize app-data --size-mib 512
./bin/veloctl volume delete app-data
```

Network create/update accept `--gateway`, `--range-start`, `--range-end`,
`--driver`, `--parent` and `--vlan`, or a complete definition with `-f FILE`.
For LAN networks, choose an explicit pool outside the router's DHCP range.
As with container updates, network updates replace the complete definition.
Deleting a network or growing/deleting a volume requires no container
references, including stopped containers; editing a network requires no
running users. Volume deletion permanently erases data and is deliberately
noninteractive for scripting. It also retries `deletion-pending` cleanup.
Offline volume usage is shown as `-`, never as a misleading zero.

### Automation and sessions

Lists use tables by default; details use JSON. `--output json` preserves the
API's JSON envelope for inventories and provides JSON results for mutations.
Logs normally print as text; `logs NAME --output json` returns `{"logs":"..."}`.
Errors go to stderr with a nonzero exit status. Commands accept flags before
or after the resource name. `container`/`network`/`volume` also accept plural
forms; `ls` and `rm` alias `list` and `delete`.

```sh
./bin/veloctl ps --output json
./bin/veloctl volume list --output json
./bin/veloctl container create --help
./bin/veloctl logout
```

For automation, pipe a password from a trusted secret provider into
`veloctl login --password-stdin`. Password arguments and password environment
variables are intentionally unsupported, to keep passwords out of process
listings and shell history.

The CLI saves only the session cookie, CSRF token, endpoint and expiry in
`~/.config/veloos/cli/session.json` (`XDG_CONFIG_HOME` is respected), using a
`0700` directory and `0600` file. Treat it as an administrator credential.
`--session-file PATH` selects a separate private session for another endpoint;
its directory must be owner-only. A saved session is never sent to a different
endpoint. Sessions expire after eight hours and are invalidated when `velod`
restarts; log in again. `logout` revokes the server session and removes the
local copy. If the daemon cannot be reached, logout reports the failure and
keeps the session so revocation can be retried.

The default HTTP timeout is four minutes (`--timeout 4m`). Failed or timed-out
mutations are not automatically retried: inspect the resource before repeating
an operation whose result is uncertain.

This is CLI support for current single-host functionality, not a Docker or
Kubernetes compatibility layer. Host readiness diagnostics remain `velod check`.

## First container

1. Open **Containers** and click **New container**. The dialog has tabs:
   General, Networking, Resources, Environment, Storage and Restart policy.
2. The suggested BusyBox command prints a message every two seconds and exits
   at once on SIGTERM, so **Shut down** is instant.
3. Leave **Power on after creation** ticked and click **Create**; the detail
   page opens.
4. Watch the **Logs** tab; use **Shut down**, **Power off** or **Delete** from
   the toolbar. Every action appears in **Recent Tasks**.

By default containers join the
`default` NAT network, with a 128 MiB memory limit, a 128-process limit, no CPU limit,
no storage mounts, `no-new-privileges`, and a default seccomp profile. The
image's configured user is respected. No host networking is provided.

### Networks (virtual switches)

The **Networks** panel lists every network with its subnet, gateway, automatic
pool, uplink and containers. **New network** opens a form with two types:

| | NAT network | LAN network (`macvlan` / `ipvlan`) |
| :--- | :--- | :--- |
| Similar to | internal virtual switch with NAT | virtual switch with a physical uplink |
| Container address | private subnet on this host | address on your physical LAN |
| Internet access | through the host (NAT) | through your LAN router |
| Published ports | yes | no; the container already has a LAN address |
| Required fields | name, subnet | name, subnet, gateway (router), parent NIC |
| VLAN | - | optional 802.1Q VLAN ID (1-4094) |

Rules worth knowing:

- Each network has an **automatic pool** (by default the lower half of the
  subnet). **Static IPs** must be outside the pool, so they can never clash with
  automatic addresses, and are unique within a network. The form shows which
  addresses are free for static IPs.
- Containers on **different networks are isolated** from each other, for NAT
  and LAN networks alike, even when two LAN networks share a NIC and VLAN or
  your router routes between them. Containers on the same network can talk
  freely. Published ports are the deliberate exception: they are open to
  everything that can reach the host, LAN containers included.
- A network can be **edited while none of its containers is running** (stopped
  containers are fine; their static IPs must still fit). It can be **deleted
  only when no container uses it**. The `default` network cannot be deleted.
- **LAN networks:** choose a pool your router's DHCP server does not use. The
  host itself cannot reach its own macvlan/ipvlan containers (a Linux rule),
  but other machines on the LAN can. Wi-Fi access points usually drop frames
  from unknown MAC addresses, so use `ipvlan` on a wireless parent; `macvlan`
  needs a wired NIC (and promiscuous mode on a VM's virtual switch).

### Container DNS

On NAT and LAN networks, `velod` provides DNS without a separate DNS process.
Running containers can resolve another attached container on the same VeloOS
network by its name (for example `web`) or its fully qualified name
`web.veloos.`. Names on other VeloOS networks are not returned; unknown
`.veloos` names receive NXDOMAIN and are never forwarded. Only IPv4 addresses
are published, with a five-second DNS TTL.

Other DNS queries go to the host's configured non-loopback upstream servers,
using the container's network route. If none are available in the host resolver
configuration, the existing fallback is `8.8.8.8` and `8.8.4.4`. The container
must be able to reach the chosen upstream; a DNS server on the host's loopback
or an unreachable host macvlan address cannot serve it. Host search domains
and resolver options are retained. Depending on these settings, an unknown
short name or a search-expanded name may be sent upstream; use the `.veloos.`
form when the name must not leave VeloOS.

The DNS listeners are private to each container's network namespace. DNS
resolution (including external lookups) is unavailable while `velod` is
stopped; running containers continue running, and listeners are recreated when
the daemon resumes. Applications may cache answers beyond the DNS TTL.
Containers using network `none` do not receive VeloOS DNS. The service limits
concurrent requests to 128 across the daemon and logs upstream and listener
errors.

Network definitions through the API (`POST /api/v1/networks`; `PUT` and `DELETE` on
`/api/v1/networks/{name}`; `GET /api/v1/host/interfaces` lists parent NICs):

```json
{ "name": "backend", "driver": "nat", "subnet": "10.88.1.0/24" }
{ "name": "office", "driver": "ipvlan", "subnet": "192.168.1.0/24",
  "gateway": "192.168.1.1", "range_start": "192.168.1.200",
  "range_end": "192.168.1.220", "parent": "eth0", "vlan": 20 }
```

### Storage (persistent volumes and host folders)

Open **Volumes** to create, grow or delete managed storage. A managed volume is
an ext4 filesystem in a file under `<data-dir>/storage/images`, mounted under
`<data-dir>/storage/mounts`. Its sparse backing file has the configured virtual
capacity and ext4 enforces that limit; actual host disk blocks are consumed as
data is written. Sparse allocation avoids reserving empty capacity, but it does
not reserve physical space for future writes. If the host filesystem fills,
writes inside the volume may fail. The supported size range is 32 MiB to 1 TiB.
Growth is allowed only while no container refers to the volume; shrinking is
refused because it can destroy data. Usable data capacity is slightly lower
than the configured maximum because ext4 needs metadata.

Use the **Storage** tab in New container or Edit settings to map:

| Source | Example | Capacity / permissions |
| :--- | :--- | :--- |
| Managed volume | `database` | Hard size limit; writable unless marked read-only |
| Host folder | `/srv/app-data` | Uses host filesystem capacity; read-only unless explicitly made writable |

Container paths must be absolute, cannot overlap each other, and cannot replace
VeloOS-managed `/etc/hosts` or `/etc/resolv.conf`. Host-folder mappings reject
`/`, `/proc`, `/sys`, `/dev` and `/run`, but other selected folders may contain
sensitive host data. Host-folder mappings default to read-only for both the
console and API; API clients must set `"read_only": false` to allow writes.
VeloOS resolves host folders when saving their mappings and refuses to start a
container if a saved folder later resolves to a different path.
On an enforcing SELinux host, each mapping must explicitly choose `private` or
`shared`; old mappings without a mode are left unchanged and cannot start until
updated. `private` assigns the container's MCS label to the source and cannot
be reused by another container. `shared` assigns the shared `s0` label for
intentional concurrent access. Both choices recursively change host file
labels, which remain after stopping or deleting the container; VeloOS does not
restore the previous labels. Back up or inspect the source before opting in.
Read-only mappings are rejected when their source contains nested mounts:
Linux recursive bind mounts would otherwise leave those nested filesystems
writable. Map the nested directory separately if needed. These checks reduce
accidental exposure but cannot stop another privileged process from changing
host paths or mounts concurrently with container startup.
Only administrators should configure these mappings.
Changing storage mappings on a running container requires **Save and restart**.
Deleting a container never deletes its volumes; delete a volume explicitly
after detaching it from every container. Host-folder contents are never
deleted by VeloOS.

The storage API is `GET /api/v1/volumes`, `POST /api/v1/volumes` with
`{"name":"database","size_mib":1024}`, `PUT /api/v1/volumes/{name}` with
`{"size_mib":2048}` to grow, and `DELETE /api/v1/volumes/{name}`. Container
create/update requests include mappings such as:

```json
{
  "mounts": [
    { "type": "volume", "source": "database", "target": "/var/lib/database", "read_only": false },
    { "type": "host_path", "source": "/srv/app-config", "target": "/etc/app", "read_only": true }
  ]
}
```

Managed volume contents survive container restart, removal and VeloOS restart,
provided the data directory and host filesystem are retained. The volume root
starts with permissive access (`0777`) so non-root container users can write;
set the ownership and permissions needed by your application. Volumes are not
backups: keep separate copies of important data.

`velod` grows a volume while it is mounted: it extends the image, then
`resize2fs` grows the filesystem through the kernel, which journals each step.
If `velod` stops or the host loses power partway through, the filesystem is
consistent at its old or a partly grown size, and `velod` finishes the growth
when it starts again. If that recovery fails, or a grow fails after extending
the image, the volume appears as **Recovery required** and cannot be attached
to containers; `velod` logs the problem and keeps serving everything else.
Correct the reported problem and retry the intended growth, or restart
`velod`. Do not delete the image to clear an error: it contains the volume's
data.

An explicitly requested deletion is recorded before its image is removed. If
cleanup fails, the volume appears as **Deletion pending** and can be retried;
after a restart, VeloOS finishes that already-requested deletion. These
interrupted-operation checks do not replace backups or guarantee recovery
after a power failure.

`velod` marks a volume while creating it. If creation is interrupted before
its metadata is saved, `velod` removes the partial image when it starts again.
An unlisted image without that mark, for example one left by an older VeloOS
version or copied into `<data-dir>/storage/images` by hand, is never
overwritten: a create with the same name refuses, and an administrator must
inspect the image before cleanup.

The volume inventory API reports `status` as `ready`, `recovery-required`, or
`deletion-pending`. Usage fields `used_bytes` and `available_bytes` are numbers
when ready and `null` when the filesystem is unavailable.

### Networking, environment and limits

The tabs of the **New container** and **Edit settings** dialogs map directly to
the API. The same request with `curl`-style JSON:

```json
{
  "id": "web",
  "image": "docker.io/library/nginx:1.27",
  "args": [],
  "env": { "MODE": "demo" },
  "network": "default",
  "static_ip": "10.42.0.200",
  "ports": [
    { "host_port": 8080, "container_port": 80, "protocol": "tcp" },
    { "host_port": 9000, "container_port": 9000, "protocol": "tcp", "host_ip": "127.0.0.1" }
  ],
  "restart": "on-failure",
  "memory_mib": 256,
  "cpus": 0.5,
  "pids_limit": 256
}
```

- `network`: a network name (default `default`) or `none` (no network at all).
  The old value `bridge` still works and means `default`.
- `static_ip`: optional fixed IPv4 address, outside the network's pool.
- `ports`: published only while the container runs. A host port can belong to
  one container at a time; a port already used by another program makes Start fail.
- `restart`: `no` (default), `on-failure` (non-zero exit), `always`, or
  `unless-stopped`. Restarts wait 1 s, doubling up to 60 s, and the delay resets
  after 10 s of healthy running. While `velod` runs, a manual **Shut down** or **Power off** cancels
  restarts for every policy. `always` and `unless-stopped` differ when `velod`
  starts again (for example after a reboot), following Docker's rules:

  | Container state before `velod` starts | `always` | `unless-stopped` |
  | :--- | :--- | :--- |
  | Was running, or crashed and waiting to restart | started | started |
  | Stopped by the user with **Shut down** or **Power off** | started again | stays stopped |
  | Created but never started | stays stopped | stays stopped |

  Restarts only happen while `velod` runs, and the restart counter resets when
  `velod` restarts. Containers stopped with an older `velod` build have no
  "stopped by user" mark, so `always` does not start them again.
- Settings can be changed later with **Edit settings** (`GET`/`PUT
  /api/v1/containers/{id}`; send only the fields to change):
  - Applied live, no restart: memory, CPU and process limits (cgroups), and
    the restart policy.
  - Need a restart: command, environment, network, static IP and ports. On a
    running container the API answers `409` unless the body contains
    `"restart_if_needed": true`; the console offers **Save and restart**.
  - Stopped containers take every change directly.
- Other power endpoints: `POST /api/v1/containers/{id}/kill` (power off) and
  `POST /api/v1/containers/{id}/restart`.
- Containers created before networking existed keep network `none`.

## Component boundaries

| Component | Responsibility |
| --- | --- |
| `cmd/velod` | Configuration, explicit setup, service wiring and graceful shutdown |
| `cmd/veloctl`, `internal/cli` | Authenticated HTTP client, resource commands and App manifest orchestration |
| `internal/auth` | Password verification, login limiting and sessions |
| `internal/host` | Read and validate Linux `/proc` statistics |
| `internal/runtime` | Single-host engine contracts, containerd adapter, container lifecycle, networking/DNS, images, persistent storage and restart policies |
| `internal/audit` | Serialize and persist action records |
| `internal/api` | HTTP validation, authentication enforcement and service orchestration |
| `ui/api.js` | Shared browser request and CSRF handling |
| `ui/components.js` | Reusable presentation components and formatting helpers |
| `ui/forms.js` | Pure parsers/formatters for form input (env, ports, state, IPv4 ranges) |
| `ui/networks.js` | The Networks panel and its create/edit dialog |
| `ui/app.js` | Screen transitions, data refresh and user actions |

The `runtime.Engine` and `host.Collector` interfaces let HTTP tests inject
deterministic implementations. Real deployment always uses the containerd client
and Linux collector. Runtime metadata already survives daemon restarts because
containerd owns it; stopping `velod` does not stop existing containers.

### Source organization

Files are grouped by responsibility inside the existing Go packages, not split
into additional services or generic plugin layers:

| Area | Entry points and supporting files |
| --- | --- |
| HTTP transport | [server.go](internal/api/server.go) wires routes; [middleware.go](internal/api/middleware.go) enforces access; [auth.go](internal/api/auth.go) handles sessions; resource handlers live in `containers.go`, `images.go`, `networks.go` and `storage.go`; [terminal.go](internal/api/terminal.go) provides the authenticated, audited websocket PTY |
| CLI | [cli.go](internal/cli/cli.go) dispatches; `auth.go` and `flags.go` handle authentication and options; resource commands live in `containers.go`, `images.go`, `networks.go` and `volumes.go`; [resources.go](internal/cli/resources.go) shares command helpers; `config.go` parses settings; [streams.go](internal/cli/streams.go) handles logs and both forms of exec |
| Terminal protocol | [protocol.go](internal/terminal/protocol.go) defines bounded binary frames shared by the API, CLI and browser |
| App manifests | [app_manifest.go](internal/cli/app_manifest.go) defines parsing/validation; [app.go](internal/cli/app.go) owns apply/down workflows over the existing API |
| Runtime contracts | [engine.go](internal/runtime/engine.go) composes `ContainerManager`, `NetworkManager`, `StorageManager` and `ImageManager`; [request.go](internal/runtime/request.go) defines and validates container settings |
| Container execution | [containerd.go](internal/runtime/containerd.go) owns the client, initialization and shared locks; [containers.go](internal/runtime/containers.go) handles records/ownership; [container_tasks.go](internal/runtime/container_tasks.go) handles task lifecycle; [exec.go](internal/runtime/exec.go) runs bounded commands and PTY sessions; `container_spec.go`, `container_network.go` and `container_logs.go` isolate configuration, network cleanup and log access |
| Networking | [network_manager.go](internal/runtime/network_manager.go) manages definitions; `netnative.go`, `firewall.go`, `netcompat.go` and `ipam.go` implement attachments, firewall cooperation and addressing; [dns.go](internal/runtime/dns.go) provides embedded discovery |
| Persistent storage | [storage.go](internal/runtime/storage.go) owns volume lifecycle; [storage_types.go](internal/runtime/storage_types.go) defines contracts/validation; [storage_state.go](internal/runtime/storage_state.go) owns metadata/recovery; [storage_mounts.go](internal/runtime/storage_mounts.go) handles filesystems; [storage_engine.go](internal/runtime/storage_engine.go) integrates engine methods and container attachments |

Dependency direction remains: startup wires services, HTTP handlers call runtime
contracts, and the containerd adapter performs host work. The CLI calls HTTP; it
does not access containerd or privileged host operations directly.

This remains a modular **single-host** daemon. Runtime mutations are intentionally
serialized to protect container, network and storage state; file organization
does not change that concurrency model. Clustering requires an explicit
distributed ownership/state and scheduling design, not simply a different
`Engine` implementation. App workflows currently run in the CLI, not a persistent
daemon-side controller.

### Code conventions (read this before adding code)

Every source file starts with a header comment explaining its role, and every
type and function has a beginner-friendly doc comment. Please keep it that way.

- **Depend on contracts, wire in `main.go`.** `runtime.Engine` composes capability
  interfaces; `host.Collector` and `io.Writer` provide other service boundaries.
  Startup creates the concrete implementations. Keep single-host implementation
  details out of HTTP handlers; new distributed semantics need their own design.
- **One reusable path per concern.**
  - `api.Server.mutate` audits and runs every state-changing action.
  - `decode`, `respond` and `fail` handle all JSON input and output.
  - `runtimeFailure` maps runtime errors to HTTP status codes.
  - `managedContainer` performs all ownership checks.
- **Name your limits.** Timeouts, sizes and security parameters are named
  constants at the top of each file, never unexplained numbers.
- **UI = small components.** `ui/components.js` returns DOM elements from plain
  data, for example `containerTable`, `showDialog` and `setSelectOptions`. Screens in `ui/app.js`
  combine them, and all HTTP goes through `ApiClient`. Insert dynamic values as text,
  never as HTML.
- **New UI file?** Add it to the `//go:embed` list in `ui/embed.go` and to the
  allowed asset paths in `internal/api/server.go`.
- **Tests use fakes, not fallbacks.** Test doubles implement the same interfaces
  but are never used by the real daemon.

The initial UI uses native JavaScript modules without frontend dependencies to
keep the first executable self-contained. This is a deliberate deviation from
the proposed React/Svelte stack, not an implementation of that future UI.

## Validation

```sh
make test
make check
make build
```

Unit tests cover authentication, request protections, runtime error propagation,
host parsing, CLI request/response behavior and UI formatting. CLI integration
tests use the real HTTP authentication, same-origin and CSRF middleware with
a fake runtime, so they require neither root nor containerd. To test the
compiled CLI's login, inventory, logout, command exit codes and failure paths as well:

```sh
make build
VELOOS_TEST_CLI_BINARY="$PWD/bin/veloctl" \
  go test ./internal/api -run '^TestCLIExecutableAgainstAPI$' -count=1 -v
```

Protocol tests can check the actual containerd
client against a test gRPC service, but do not start a real task.

An opt-in live test uses the real runtime and host networking through the HTTP
handlers. It pulls `docker.io/library/busybox:1.37` and checks start, logs,
stop and delete; a container IP; a published port serving a page on
`127.0.0.1` and on the host's LAN address; the supervisor restoring a deleted
firewall table; a container on another network being blocked from direct
access but allowed through the published port; outbound DNS/NAT (reported,
not required); NAT rule cleanup; and an `on-failure`
container being restarted and then stopped. The network tests create two NAT
networks and check static IPs, same-network reachability, cross-network
isolation and the in-use edit/delete guards; then they create a throw-away
dummy NIC and check `ipvlan` and `macvlan` networks on two VLANs. A final test
puts two LAN networks on the same dummy NIC and VLAN, adds a temporary host
interface that routes between them, and checks that LAN-to-LAN and NAT-to-LAN
traffic is blocked. It then removes VeloOS's rules to prove the path really
works, and checks that `velod` restores them in running containers. Test containers, custom networks, veths and VLAN links are removed on exit.
The default `velo0` bridge and `veloos` containerd namespace may remain, along
with the pulled image. NAT setup also enables IPv4 forwarding and installs the
`ip veloos` nftables table; those host settings can persist after the test.
This test requires root and registry access, so compile it first and run it
with sudo:

**Run live container/network tests only on a disposable test host.** They use
the normal VeloOS containerd namespace and supervisor and may affect existing
VeloOS containers or host network-isolation rules.

```sh
mkdir -p bin
go test -c -o ./bin/veloos-api-live.test ./internal/api
sudo env VELOOS_TEST_CONTAINERD_SOCKET=/run/containerd/containerd.sock \
  ./bin/veloos-api-live.test -test.run '^TestLive' -test.v -test.timeout=15m
```

The firewall rules can be checked against the real kernel without touching the
host's firewall: this test loads them into a throw-away network namespace and
compares the kernel's own listing with what VeloOS meant to install:

```sh
go test -c -o ./bin/veloos-runtime-live.test ./internal/runtime
sudo env VELOOS_TEST_FIREWALL=1 \
  ./bin/veloos-runtime-live.test -test.run '^TestLiveFirewall' -test.v
```

The DNS namespace test uses three temporary network namespaces and a fake
upstream, without modifying host firewall rules or existing containers. It
checks UDP/TCP lookups, network-scoped names, forwarding and listener recovery;
it does not exercise real NAT or LAN interfaces:

```sh
go test -c -o ./bin/veloos-runtime-live.test ./internal/runtime
sudo env VELOOS_TEST_DNS=1 \
  ./bin/veloos-runtime-live.test -test.run '^TestLiveContainerDNSNamespaces$' -test.v
```

The log-rotation live test uses a private containerd namespace, temporary
directories and network `none`. It does not start the network supervisor or
modify host firewall rules. It checks actual archive sizes and that a real
shim keeps appending after rotation and a client restart:

```sh
go test -c -o ./bin/veloos-runtime-live.test ./internal/runtime
sudo env VELOOS_TEST_CONTAINERD_SOCKET=/run/containerd/containerd.sock \
  ./bin/veloos-runtime-live.test -test.run '^TestLiveLogRotation$' -test.v -test.timeout=3m
```

Image pruning can also be tested in a private containerd namespace without
starting tasks or changing host networking:

```sh
go test -c -o ./bin/veloos-runtime-live.test ./internal/runtime
sudo env VELOOS_TEST_CONTAINERD_SOCKET=/run/containerd/containerd.sock \
  ./bin/veloos-runtime-live.test -test.run '^TestLiveImagePrune$' -test.v -test.timeout=3m
```

Recovery of an interrupted container deletion is tested the same way. The test
recreates the state a crash inside the deletion leaves (container marked,
snapshot gone, record, log and generated files still present). It then checks
that the container cannot start, and that startup recovery and the supervisor
each remove it completely:

```sh
go test -c -o ./bin/veloos-runtime-live.test ./internal/runtime
sudo env VELOOS_TEST_CONTAINERD_SOCKET=/run/containerd/containerd.sock \
  ./bin/veloos-runtime-live.test -test.run '^TestLiveInterruptedDeleteRecovery$' -test.v -test.timeout=3m
```

For storage alone, these tests use temporary directories and a separate
containerd namespace, and do not start the VeloOS supervisor or modify its
network-isolation rules. They require root, loop devices, ext4 tools,
containerd and access to the BusyBox image:

```sh
mkdir -p bin
go test -c -o ./bin/veloos-api-live.test ./internal/api
go test -c -o ./bin/veloos-runtime-live.test ./internal/runtime
sudo env VELOOS_TEST_CONTAINERD_SOCKET=/run/containerd/containerd.sock \
  ./bin/veloos-api-live.test -test.run '^TestLiveStorageMappings$' -test.v -test.timeout=10m
sudo env VELOOS_TEST_STORAGE=1 \
  ./bin/veloos-runtime-live.test -test.run '^TestLive(ManagedVolumeStorage|InterruptedVolumeGrowth)$' -test.v -test.timeout=5m
```

`TestLiveInterruptedVolumeGrowth` leaves a volume as a crash during growth
would (image extended, filesystem partly grown or not grown, mounted or
unmounted, recovered size not saved) and checks that restarting the volume
manager finishes the growth with the data intact and `e2fsck -f -n` clean.

The tests check the lifecycle on the host where they are run. They do not
certify kernel isolation, resource enforcement, or completion of M1.

### Footprint

`test/footprint.sh` measures a running, initialized velod. It starts idle
BusyBox containers (named `fp-test-*`, network `none` by default), and for
each count records velod's RSS, PSS, peak RSS and CPU. containerd and the
VeloOS containerd shims are reported separately. It also records binary and
data-directory sizes, plus host used memory (`MemTotal - MemAvailable`) before
login. Counts are additional test containers, not the total running on the
host; existing workloads contribute to the process measurements.
All test containers are deleted when it exits.

```sh
sudo VELOOS_PASSWORD_FILE=/root/veloos-admin.pw COUNTS="0 10 25" ./test/footprint.sh
```

The report is a Markdown file (`OUTPUT`, default `footprint-HOST-TIME.md`).
`IMAGE`, `NETWORK`, `SETTLE`, `SAMPLE`, `VELOOS_SERVER` and `VELOCTL` can be
overridden.

The report separates memory before and after its login from the later container
measurements. These are not cold-start measurements if the daemon has already
handled requests. Peak RSS is a lifetime high-water mark, not idle usage.

Password verification intentionally needs a temporary 64 MiB Argon2id workspace
(three passes, two threads). After each verification, successful or not, VeloOS
collects garbage and returns unused heap pages to the OS before allowing the next
hash to start. This reduces post-login idle memory without weakening password
hashing or imposing a daemon-wide memory limit. It does add reclamation work to
login and can briefly pause other goroutines; it does not run on every API request.
Transient login peaks remain expected. Authentication allocation and timing
profiles can be reproduced without starting containers:

```sh
mkdir -p bin
go test ./internal/auth -run '^$' -bench '^BenchmarkLogin$' -benchmem \
  -memprofile=bin/auth-memory.pprof -o bin/auth-profile.test
go tool pprof -top -alloc_space bin/auth-profile.test bin/auth-memory.pprof
```

Allocated bytes per login should still include the 64 MiB workspace. Use RSS/PSS
after login to evaluate reclamation, rather than treating cumulative allocations
or peak RSS as a leak.

### Distribution matrix

`test/vm/matrix.sh` checks release packages on real distributions in
throwaway KVM guests made from official cloud images, listed in
`test/vm/distros.conf`. Debian and Ubuntu install the `.deb`, EL, Fedora and
openSUSE install the `.rpm`, and Arch and Alpine (OpenRC) use the tarball
installer. Every guest gets upstream static containerd and runc, so all
distributions run the same runtime versions. On openSUSE images that ship
`kernel-default-base`, the install phase replaces it with `kernel-default`
so `ipvlan` is tested instead of skipped.

By default, each guest runs these phases in order:

1. `install`: the package, upstream containerd and runc;
2. `check`: `velod check`;
3. `live`: the live Go suites as root;
4. `service`: initializes VeloOS, starts the service and a `restart=always`
   container, runs the footprint script, then kills `velod` and checks that
   systemd or OpenRC restarts it and the container keeps running;
5. `backup-restore`: restores the data-directory archive and verifies a marker
   in a managed volume;
6. `interrupted-ops`: kills `velod` at several points of container run, stop,
   restart and delete, network create and delete, and volume create, resize and
   delete; each object must converge to fully present or fully absent (a
   resized volume: ready at its old or new size with its data, and able to
   grow), with no leftover containerd objects, snapshots, IP leases, mounts,
   loop devices or image files;
7. `host-firewall`: enables the distribution's host firewall (ufw on Debian
   and Ubuntu, firewalld on EL, Fedora and openSUSE), then reloads and restarts
   it, checking inbound published-port and outbound container traffic each time;
8. `powercut-prep`, `powercut`, `powercut-verify`: a `restart=always` container
   writes to a managed volume, `matrix.sh` kills QEMU (a power cut) and boots
   it again; services, containers, fsynced volume data and the lifecycle must
   recover;
9. `reboot`, `verify`: a clean reboot, after which containerd, velod and the
   container must be back;
10. `selinux-audit`: on SELinux-enforcing distributions, fails on any AVC
    record logged since VeloOS was installed and checks that containers run as
    `container_t`.

`host-firewall` and `selinux-audit` run only on the distributions that list
them in `distros.conf`; the summary shows `n/a` elsewhere.

Phases outside the default run:

- `footprint-long` is the memory gate. It deletes the recovery-test container,
  waits ten minutes with no workload and again with ten idle containers, then
  requires containerd + velod PSS with no workload below 90 MiB and velod PSS
  with ten containers below 40 MiB. Host used memory is recorded for
  information only, because it depends on the distribution image.
- `workload` runs 50 `restart=always` containers on the default network;
  three of them write 1 MiB of random data with `fsync` to their own managed
  volume, continuously. It measures velod's and containerd's disk writes with no
  API activity, then the latency of interactive operations under that write load,
  then soaks for two hours with periodic churn and restarts. It fails on any
  failed operation, a p95 of 1 s or more for list, inspect, exec, host info or
  console reads, a velod restart, an unexpected automatic container restart,
  velod PSS growth of 8 MiB or more, growth of more than five open files, or
  leftover resources.
  `WORKLOAD_CONTAINERS`, `SOAK_SECONDS`, `IDLE_WRITE_SECONDS` and
  `LATENCY_ROUNDS` can be set with `GUEST_ENV`.
- `upgrade` and `rollback` follow the README procedures from the release in
  `ARTIFACT_DIR` to the one in `UPGRADE_ARTIFACT_DIR` and back, with data and
  workloads kept.

```sh
MEMORY_MIB=1024 CONTAINERD_VERSION=2.1.0 \
  PHASES="install check service footprint-long" test/vm/matrix.sh debian-12
CONTAINERD_VERSION=2.1.0 PHASES="install check service workload" test/vm/matrix.sh debian-12
ARTIFACT_DIR=old UPGRADE_ARTIFACT_DIR=new \
  PHASES="install check service upgrade rollback" test/vm/matrix.sh ubuntu-24.04
```

Guests use QEMU user-mode networking with SSH forwarded to `127.0.0.1` only,
so host interfaces and firewall rules are not changed. It needs `/dev/kvm`,
`qemu-system-x86`, `qemu-utils`, `cloud-image-utils`, Go, and what
`packaging/build-release.sh` needs.

```sh
test/vm/matrix.sh ubuntu-24.04                 # one distribution
JOBS=3 test/vm/matrix.sh                       # all of them, three at a time
ARTIFACT_DIR=dist PHASES="install check" test/vm/matrix.sh rocky-9 alpine-3.22
```

Images and downloads are cached in `~/.cache/veloos-vm` (`REFRESH=1`
downloads them again). Results, logs, footprint reports and `summary.md` are
written to `test/vm/results/TIME/`. `KEEP_VM=1` leaves guests running for
debugging. `MEMORY_MIB`, `CPUS`, `CONTAINERD_VERSION`, `RUNC_VERSION` and
`GUEST_ENV` (space-separated `NAME=VALUE` settings for the guest phases) can
be overridden.

## Release qualification (1.0.0)

Unless stated otherwise, every result below used 1.0.0 x86_64 packages built
from the release source, upstream static containerd and runc 1.3.4, in 2-vCPU
guests with 2 GiB of memory.
containerd 2.1.0 is the minimum supported version; 2.2.1 was tested as well.

### Distribution matrix results

Every default phase (listed under **Distribution matrix**) passed on all ten
distributions at containerd 2.1.0:

| Distribution | Package | Init | Default phases | `host-firewall` | `selinux-audit` |
|---|---|---|---|---|---|
| Ubuntu 24.04 | deb | systemd | PASS | PASS (ufw) | n/a |
| Ubuntu 22.04 | deb | systemd | PASS | PASS (ufw) | n/a |
| Debian 13 | deb | systemd | PASS | PASS (ufw) | n/a |
| Debian 12 | deb | systemd | PASS | PASS (ufw) | n/a |
| Rocky Linux 9 | rpm | systemd | PASS | PASS (firewalld) | PASS |
| AlmaLinux 9 | rpm | systemd | PASS | PASS (firewalld) | PASS |
| Fedora 45 | rpm | systemd | PASS | PASS (firewalld) | PASS |
| openSUSE Tumbleweed | rpm | systemd | PASS | PASS (firewalld) | PASS |
| Arch Linux | tarball | systemd | PASS | n/a | n/a |
| Alpine 3.22 | tarball | OpenRC | PASS | n/a | n/a |

Results: [nine distributions](test/vm/results/ga-matrix-final-20261127-235705/summary.md)
and [openSUSE Tumbleweed](test/vm/results/ga-matrix-final-opensuse-refresh-20261128-100732/summary.md).
In the nine-distribution run, openSUSE Tumbleweed failed only `powercut-verify`:
its minimal image has no `cmp` or `diff`, which the test used to compare
container inventories. The test now compares them in the shell; nothing in
VeloOS changed. A rerun from the cached image could not install `ipvlan`
because Tumbleweed's repository had moved past that image's kernel; with a
refreshed image (snapshot 20261126, kernel 7.3.5-2) every phase passed.
Tumbleweed is a rolling release, so this result covers that snapshot.

containerd 2.2.1 was tested with the final packages by the upgrade/rollback
rehearsal (Ubuntu 24.04, Alpine 3.22 and Rocky Linux 9) and the memory gate
below. Earlier in qualification, a pre-release build (version 0.0.0, before
the fixes listed under **Failure recovery**) also passed a matrix of all ten
distributions with fewer phases at 2.2.1 ([results](test/vm/results/matrix-ga-20261127/summary.md),
[Arch/Alpine rerun](test/vm/results/matrix-ga-tar-20261127/summary.md)).

### Memory

On Debian 12's generic cloud image in a 1-GiB guest, after ten minutes with
no workload (`footprint-long`):

| containerd | containerd + velod PSS, no workload | velod PSS, 10 idle containers | Shim PSS per container | Host used memory |
|---|---:|---:|---:|---:|
| 2.1.0 | 84.3 MiB (limit 90) | 30.2 MiB (limit 40) | 6.3 MiB | 291.6 MiB |
| 2.2.1 | 88.4 MiB (limit 90) | 29.7 MiB (limit 40) | 6.5 MiB | 276.8 MiB |

Results: [2.1.0](test/vm/results/mem-gate-final-ctd210-20261128-103152/debian-12/veloos-results/footprint-10min.md),
[2.2.1](test/vm/results/mem-gate-final-ctd221-20261128-103554/debian-12/veloos-results/footprint-10min.md).
velod's own PSS was 27.9 MiB with no workload in both runs; the rest is
containerd, whose idle PSS varied by about 5 MiB between otherwise identical
runs (an earlier pre-release run measured 88.8 MiB at 2.1.0 and 85.3 MiB at
2.2.1). The margin to the 90 MiB gate is therefore small with containerd's
default configuration.
Host used memory is informational: it depends on the image and is above
VeloOS's long-term 150 MiB target for a minimal install on this cloud image.
Disabling containerd's CRI plugins (see **Prerequisites**) lowered idle
containerd PSS by a further 13.1 MiB.

### Workload and endurance

The `workload` phase passed on Debian 12 (deb, systemd) and Alpine 3.22
(tarball, OpenRC) at containerd 2.1.0
([summary](test/vm/results/workload-soak-ga-20261128-100443/summary.md);
reports for [Debian 12](test/vm/results/workload-soak-ga-20261128-100443/debian-12/veloos-results/workload.md)
and [Alpine 3.22](test/vm/results/workload-soak-ga-20261128-100443/alpine-3.22/veloos-results/workload.md)).
Each guest ran 51 containers (the 50 of the phase plus the matrix's
`restart=always` container) with one shim each. Three of them wrote 1 MiB of
random data with `fsync` to their own 128 MiB managed volume, continuously,
with a CPU limit of 0.5 each; each completed about 225,000 such writes during
the soak.

- Host used memory with the workload: 679 MiB (Debian 12), 654 MiB
  (Alpine 3.22). The lowest MemAvailable during the soak was 1094 MiB and
  1213 MiB.
- With no API activity for 600 s, neither velod nor containerd wrote any bytes
  to storage. velod made about 100,000 write system calls in that time;
  that count includes socket IPC with containerd.

Latency in ms (Debian 12 / Alpine 3.22). Pre-soak interactive operations
have 100 samples each with all containers and volume writers running.
Pre-soak `run` has 50 samples from the initial ramp-up, not from a fully
loaded host; soak `run` measures short-lived containers with the full
workload already running:

| Operation | Pre-soak: p95 | Pre-soak: max | 2 h soak: p95 | 2 h soak: max |
|---|---:|---:|---:|---:|
| list | 210 / 180 | 320 / 230 | 350 / 310 | 760 / 560 |
| inspect | 40 / 30 | 60 / 50 | 60 / 50 | 130 / 100 |
| exec | 300 / 330 | 630 / 470 | 430 / 380 | 830 / 820 |
| host info | 20 / 20 | 30 / 20 | 30 / 30 | 70 / 70 |
| console page | 20 / 10 | 30 / 20 | 30 / 20 | 80 / 40 |
| run (create + start) | 2350 / 2210 | 3190 / 2980 | 2650 / 2650 | 10920 / 12200 |
| delete | — | — | 530 / 420 | 740 / 620 |
| restart | — | — | 1620 / 1540 | 1861 / 1760 |

The soak ran 1216 / 1234 rounds of list, inspect, exec, host info and a
console page, 5 s apart. Every sixth round, a short-lived container was run
and then deleted (202 / 205 times). Every 30th round, a container that traps
`SIGTERM` was restarted (40 / 41 times). Over the two hours:

- No operation failed, no container restarted automatically, and velod kept
  the same PID.
- velod's open files stayed at 113.
- velod's median PSS was 32 MiB during minutes 10-30 and 33 MiB during
  minutes 100-120 (Debian 12; maximum 34 MiB). On Alpine 3.22 it was 30 MiB
  in both windows (maximum 32 MiB). containerd's PSS peaked at 66 / 64 MiB.
- No containerd leases, snapshots or IPAM addresses were left over.

Most short-lived container runs took 2.1 s (median). Five of the 407 took
7.3–12.2 s (three on Debian 12, two on Alpine 3.22); every other run took
under 3.7 s. The phase does not record per-step timings, so the cause of
these outliers was not isolated. Unlike list, inspect, exec, host info and
console reads, container creation has no latency gate.

### Failure recovery

- **Daemon crash:** every matrix guest kills `velod` in its `service` phase;
  systemd and OpenRC's `supervise-daemon` restart it and the `restart=always`
  container keeps running.
- **Interrupted operations and power cut:** both are default matrix phases
  (above). They found three product bugs, all fixed in 1.0.0:
  - Killing `velod` early in `volume create` left an unrecorded image file
    that blocked creating the same name again. `velod` now marks a volume
    while it is being created and removes unfinished ones when it starts.
  - Killing `velod` 0.1 s into `container delete` on Rocky Linux 9 left a
    container that could never start again: containerd removes the
    container's snapshot before its record, and `velod` died in between
    ([results](test/vm/results/ga-matrix-20261127-215404/rocky-9/interrupted-ops.log)).
    `velod` now marks a container before deleting anything and removes its
    logs and generated files before the containerd record. When it starts,
    it finishes any marked deletion before serving the API; the supervisor
    retries any that startup could not finish.
  - Killing `velod` 0.05 s into `volume resize` on Debian 13 interrupted an
    offline `resize2fs`. The filesystem was left in a state `e2fsck -p` would
    not repair, and `velod` exited at every start because of that one volume
    ([log](test/vm/results/ga-matrix-20261127-225219/debian-13/velod-resize-crashloop.log)).
    Volumes now grow while mounted, through the kernel's journaled online
    growth, and `velod` finishes an interrupted grow when it starts. A volume
    it cannot recover is reported as recovery-required while `velod` keeps
    running. The phase now kills `velod` at five points during a resize and
    requires the volume to be ready with its data, then to grow.
- **Upgrade and rollback:** 0.9.0 → 1.0.0 → 0.9.0 with data and a running
  `restart=always` container kept, using the procedures in **Upgrade** and
  **Rollback**. There is no earlier public release; 0.9.0 was a development
  build from earlier in qualification, packaged the same way. It passed on
  Ubuntu 24.04 (deb) and Alpine 3.22 (tarball, OpenRC)
  ([results](test/vm/results/upgrade-rollback-final-20261127-235839/summary.md)) and
  Rocky Linux 9 (rpm)
  ([results](test/vm/results/upgrade-rollback-rpm-final-20261128-000655/summary.md)),
  with the final 1.0.0 artifacts at containerd 2.2.1.

### Host security

- **SELinux:** on Rocky Linux 9, AlmaLinux 9, Fedora 45 and openSUSE
  Tumbleweed, enforcing, containers run as `container_t` with a private MCS
  category pair. The `selinux-audit` phase found no AVC records from
  installation through the crash, interruption, firewall, power-cut and reboot
  phases. Volume and host-folder mappings need an explicit `private` or
  `shared` relabel mode on enforcing hosts (see **Storage**).
- **Host firewalls:** the `host-firewall` phase turns on the distribution's
  own firewall with its default policy, reloads it, then disables and
  re-enables it (ufw) or stops and restarts it (firewalld). After each step it
  records how long VeloOS took to restore its rules, fetches a page from a
  container's published port through a client in a separate network namespace
  (standing in for a LAN client), and checks that the container reaches
  `example.com`.
  - ufw 0.36.1–0.36.2 (Ubuntu 22.04 and 24.04, Debian 12 and 13), which sets
    the FORWARD policy to DROP: VeloOS's rules were present 3–8 s after
    `ufw enable` and 0 s after `ufw reload` or a disable and enable.
  - firewalld 1.3.4 (Rocky Linux 9, AlmaLinux 9) and 2.5.2 (Fedora 45,
    openSUSE Tumbleweed), nftables backend: `velo0` was back in the `trusted`
    zone 1–12 s after `firewall-cmd --reload` and 8–12 s after a restart.
    Container traffic also worked while firewalld was stopped.
  - Arch Linux and Alpine enable no host firewall by default and skip the
    phase.

  Logs: `host-firewall.log` in each distribution's directory of the
  [matrix results](test/vm/results/ga-matrix-final-20261127-235705/summary.md).

### Platform scope

- x86_64 only. ARM64 builds are refused by `packaging/build-release.sh`
  until they are qualified.
- The ten distributions above, with containerd 2.1.0 or newer. The matrix
  used upstream release binaries; distribution-provided containerd packages
  were not part of it.
- VeloOS's reference hardware profile is a 7200 rpm HDD; the qualification
  guests used qcow2 images on the test host's NVMe SSD.

## Current limitations

- Docker Compose/Kubernetes compatibility, IPv6 container networking,
  ingress/reverse-proxy integration, multiple hosts, scheduling and HA are not
  part of 1.0.0.
- Container networks are IPv4 only. Moving a running container to another
  network requires delete and re-create. Isolation covers IPv4 between VeloOS
  networks; it does not filter a LAN container's traffic to other devices on
  its own LAN (that is what a LAN network is for).
- Host firewalls other than ufw and firewalld were not qualified. With the
  legacy (non-nftables) iptables backend, VeloOS restores its compatibility
  rules only at its one-minute check; see **Prerequisites**.
- SELinux mappings are not relabeled automatically when their mode changes;
  relabels are recursive and persist on host files.
- GPU device assignment is not implemented. Restart policies are applied by
  `velod`, not by containerd, so they pause while `velod` is stopped.
- There is one administrator account. The console's Sessions page lists active
  sign-ins and lets the administrator revoke other sessions. Multiple accounts,
  viewer/operator roles, per-resource RBAC and commercial licensing are not
  implemented.
- The default listener is loopback-only HTTP. Session cookies are `HttpOnly` and
  `SameSite=Strict`; the `Secure` flag is set for HTTPS connections. Remote
  access requires the TLS configuration described above.
- Sessions live in memory; daemon restart requires signing in again.
- Container mutations are serialized for correctness; concurrent reads continue.
  Creating and starting a container took about 2 s with 50 running, and
  7–12 s in about 1% of runs under sustained `fsync` load (see **Workload and
  endurance**).
- Container logs rotate periodically, not under a hard quota. Rotation pauses
  while `velod` is stopped, and copy/truncate may lose concurrent writes. See
  **Container log retention** above for limits and trade-offs.
- Audit files are synced and retained within a configured file-count/size
  bound. They are not tamper-proof; their owner can edit them, so this is not
  an enterprise audit retention solution.
- Container images remain cached after container deletion until explicitly
  pruned; automatic image cleanup is not implemented.
- Argon2id temporarily uses about 64 MiB during a login, on top of the idle
  figures above.

## Source, security and license

The source code is at <https://github.com/pktyagi1/veloos>; release packages
and `SHA256SUMS` are attached to its GitHub Releases. Report security
vulnerabilities privately as described in [SECURITY.md](SECURITY.md), not in
public issues.

VeloOS is licensed under the Apache License, Version 2.0; see [LICENSE](LICENSE)
and [NOTICE](NOTICE). Release artifacts also include `THIRD_PARTY_NOTICES` for
the bundled Go modules.

## Trademarks

VMware, vCenter, vSphere and ESXi are trademarks of Broadcom Inc. VeloOS is an
independent project and is not affiliated with, sponsored or endorsed by
Broadcom or VMware.
