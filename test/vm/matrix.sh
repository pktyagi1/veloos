#!/usr/bin/env bash
# Boots throwaway KVM guests for each distribution in distros.conf, installs
# VeloOS from the release packages and runs the guest phases (see guest.sh).
#
#   test/vm/matrix.sh                     # every distribution, one at a time
#   JOBS=3 test/vm/matrix.sh ubuntu-24.04 rocky-9 alpine-3.22
#   ARTIFACT_DIR=dist test/vm/matrix.sh   # reuse packages from build-release.sh
#   ARTIFACT_DIR=old UPGRADE_ARTIFACT_DIR=new PHASES="install service upgrade rollback" test/vm/matrix.sh
#   GUEST_ENV="SOAK_SECONDS=600" PHASES="install check service workload" test/vm/matrix.sh debian-12
#
# host-firewall and selinux-audit run only where distros.conf lists them and
# are reported as n/a on the other distributions.
#
# Guests use QEMU user-mode networking with SSH forwarded to 127.0.0.1 only,
# so the host's interfaces, bridges and firewall are never changed.
set -euo pipefail

here=$(cd -- "$(dirname -- "$0")" && pwd)
root=$(cd -- "$here/../.." && pwd)
CACHE_DIR=${CACHE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/veloos-vm}
RESULTS_DIR=${RESULTS_DIR:-$root/test/vm/results/$(date +%Y%m%d-%H%M%S)}
JOBS=${JOBS:-1}
MEMORY_MIB=${MEMORY_MIB:-2048}
CPUS=${CPUS:-2}
DISK_SIZE=${DISK_SIZE:-12G}
PHASES=${PHASES:-"install check live service backup-restore interrupted-ops host-firewall powercut-prep powercut powercut-verify reboot verify selinux-audit"}
# These run only on distributions that list them in distros.conf.
OS_PHASES="host-firewall selinux-audit"
KEEP_VM=${KEEP_VM:-0}
GUEST_ENV=${GUEST_ENV:-}
REFRESH=${REFRESH:-0}
CONTAINERD_VERSION=${CONTAINERD_VERSION:-2.2.1}
RUNC_VERSION=${RUNC_VERSION:-1.3.4}
VERSION=${VERSION:-0.0.0}

fail() { echo "matrix: $*" >&2; exit 1; }
for tool in qemu-system-x86_64 qemu-img cloud-localds ssh scp ssh-keygen curl go ss; do
	command -v "$tool" >/dev/null || fail "missing $tool (apt install qemu-system-x86 qemu-utils cloud-image-utils openssh-client curl iproute2)"
done
[ -r /dev/kvm ] && [ -w /dev/kvm ] || fail "/dev/kvm is not accessible; add yourself to the kvm group"
[[ "$JOBS" =~ ^[1-9][0-9]*$ ]] || fail "JOBS must be a positive integer"
for assignment in $GUEST_ENV; do
	[[ "$assignment" =~ ^[A-Z_][A-Z0-9_]*=[A-Za-z0-9._-]*$ ]] || fail "GUEST_ENV entries must be NAME=VALUE without spaces or quotes: $assignment"
done

declare -A image_url package_kind os_phases
order=()
while read -r name kind url extra _; do
	[[ -z "$name" || "$name" == \#* ]] && continue
	[ -n "$extra" ] || fail "distros.conf: $name has no OS_PHASES column (use - for none)"
	for phase in ${extra//,/ }; do
		[[ "$phase" == - || " $OS_PHASES " == *" $phase "* ]] || fail "distros.conf: $name lists unknown OS phase '$phase'"
	done
	image_url[$name]=$url
	package_kind[$name]=$kind
	os_phases[$name]=$extra
	order+=("$name")
done < "${DISTROS_FILE:-$here/distros.conf}"
# phase_applies NAME PHASE: OS-specific phases run only where distros.conf
# qualifies them; every other phase runs everywhere.
phase_applies() {
	[[ " $OS_PHASES " != *" $2 "* || ",${os_phases[$1]}," == *",$2,"* ]]
}
selected=("$@")
[ "${#selected[@]}" -gt 0 ] || selected=("${order[@]}")
for name in "${selected[@]}"; do
	[ -n "${image_url[$name]:-}" ] || fail "unknown distribution '$name' (see distros.conf)"
done

mkdir -p "$CACHE_DIR" "$RESULTS_DIR"
RESULTS_DIR=$(cd -- "$RESULTS_DIR" && pwd)
work=$(mktemp -d /tmp/veloos-matrix.XXXXXX)
cleanup() {
	jobs -p | xargs -r kill 2>/dev/null || true
	for pidfile in "$work"/*/qemu.pid; do
		[ -f "$pidfile" ] && [ "$KEEP_VM" != 1 ] && kill "$(cat "$pidfile")" 2>/dev/null || true
	done
	case "$work" in /tmp/veloos-matrix.*) [ "$KEEP_VM" = 1 ] || rm -rf -- "$work" ;; esac
}
trap cleanup EXIT
trap 'exit 130' INT TERM

download() {
	local url=$1 target=$2
	if [ -s "$target" ] && [ "$REFRESH" != 1 ]; then
		return
	fi
	echo "matrix: downloading $url" >&2
	curl -fsSL --retry 3 -o "$target.part" "$url"
	mv -f "$target.part" "$target"
}

# Payload copied into every guest.
payload=$work/payload
mkdir -p "$payload/artifacts"
if [ -n "${ARTIFACT_DIR:-}" ]; then
	cp "$ARTIFACT_DIR"/veloos* "$payload/artifacts/"
else
	echo "matrix: building release artifacts $VERSION" >&2
	"$root/packaging/build-release.sh" "$VERSION" "$payload/artifacts"
fi
ls "$payload"/artifacts/*.deb "$payload"/artifacts/*.rpm "$payload"/artifacts/*.tar.gz >/dev/null ||
	fail "artifacts must include a .deb, an .rpm and a .tar.gz"
tarballs=("$payload"/artifacts/veloos-*-linux-amd64.tar.gz)
[ "${#tarballs[@]}" -eq 1 ] && [ -f "${tarballs[0]}" ] || fail "artifacts must include exactly one veloos-VERSION-linux-amd64.tar.gz"
VERSION=$(basename "${tarballs[0]}" -linux-amd64.tar.gz)
VERSION=${VERSION#veloos-}
echo "$VERSION" > "$payload/expected-version"
# UPGRADE_ARTIFACT_DIR holds a newer release for the upgrade/rollback phases;
# "install" then installs the older release from ARTIFACT_DIR.
if [ -n "${UPGRADE_ARTIFACT_DIR:-}" ]; then
	mkdir -p "$payload/upgrade"
	cp "$UPGRADE_ARTIFACT_DIR"/veloos* "$payload/upgrade/"
	tarballs=("$payload"/upgrade/veloos-*-linux-amd64.tar.gz)
	[ "${#tarballs[@]}" -eq 1 ] && [ -f "${tarballs[0]}" ] || fail "UPGRADE_ARTIFACT_DIR must include exactly one release tarball"
	upgrade_version=$(basename "${tarballs[0]}" -linux-amd64.tar.gz)
	echo "${upgrade_version#veloos-}" > "$payload/upgrade-version"
fi
echo "matrix: building live test binaries" >&2
(cd "$root" && CGO_ENABLED=0 go test -c -o "$payload/api.test" ./internal/api &&
	CGO_ENABLED=0 go test -c -o "$payload/runtime.test" ./internal/runtime)
download "https://github.com/containerd/containerd/releases/download/v$CONTAINERD_VERSION/containerd-static-$CONTAINERD_VERSION-linux-amd64.tar.gz" \
	"$CACHE_DIR/containerd-static-$CONTAINERD_VERSION-linux-amd64.tar.gz"
download "https://github.com/opencontainers/runc/releases/download/v$RUNC_VERSION/runc.amd64" "$CACHE_DIR/runc-$RUNC_VERSION.amd64"
cp "$CACHE_DIR/containerd-static-$CONTAINERD_VERSION-linux-amd64.tar.gz" "$payload/containerd.tar.gz"
cp "$CACHE_DIR/runc-$RUNC_VERSION.amd64" "$payload/runc"
cp "$here/guest.sh" "$root/test/footprint.sh" "$payload/"
chmod 0755 "$payload"/*.sh "$payload"/*.test "$payload/runc"

ssh-keygen -q -t ed25519 -N '' -C veloos-matrix -f "$work/id_ed25519"
pubkey=$(cat "$work/id_ed25519.pub")

for name in "${selected[@]}"; do
	url=${image_url[$name]}
	download "$url" "$CACHE_DIR/$name-$(basename "$url")"
done

port_lock=$work/ports
free_port() {
	local port
	exec 9>"$port_lock"
	flock 9
	for port in $(seq 22220 22399); do
		if ! grep -qx "$port" "$work/ports.used" 2>/dev/null &&
			! ss -Hltn "sport = :$port" | grep -q .; then
			echo "$port" >> "$work/ports.used"
			flock -u 9
			echo "$port"
			return
		fi
	done
	flock -u 9
	return 1
}

run_vm() {
	local name=$1 kind=${package_kind[$1]} url=${image_url[$1]}
	local vm=$work/$name out=$RESULTS_DIR/$name port
	mkdir -p "$vm" "$out"
	port=$(free_port) || { echo "no free SSH port" > "$out/error.txt"; return 1; }
	local ssh_opts=(-i "$work/id_ed25519" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null
		-o LogLevel=ERROR -o ConnectTimeout=5 -o ServerAliveInterval=15 -o BatchMode=yes)
	vssh() { ssh "${ssh_opts[@]}" -p "$port" root@127.0.0.1 "$@"; }

	qemu-img create -q -f qcow2 -F qcow2 -b "$CACHE_DIR/$name-$(basename "$url")" "$vm/disk.qcow2" "$DISK_SIZE"
	# Without PAM (Alpine) sshd refuses key logins for a "!"-locked root, so
	# "*" keeps password logins impossible while allowing the matrix key.
	# Only edit an existing /etc/ssh/sshd_config: creating one on openSUSE
	# would shadow the vendor /usr/etc/ssh/sshd_config (UsePAM, Include).
	cat > "$vm/user-data" <<-EOF
		#cloud-config
		hostname: veloos-$name
		disable_root: false
		ssh_pwauth: false
		ssh_authorized_keys:
		  - $pubkey
		write_files:
		  - path: /root/.ssh/authorized_keys
		    owner: root:root
		    permissions: '0600'
		    content: |
		      $pubkey
		  - path: /etc/ssh/sshd_config.d/00-00-veloos-matrix.conf
		    owner: root:root
		    permissions: '0600'
		    content: |
		      PermitRootLogin yes
		      PasswordAuthentication no
		runcmd:
		  - [sh, -c, "sed -i 's/^root:![^:]*:/root:*:/' /etc/shadow; if [ -f /etc/ssh/sshd_config ]; then if grep -q '^PermitRootLogin ' /etc/ssh/sshd_config; then sed -i 's/^PermitRootLogin .*/PermitRootLogin yes/' /etc/ssh/sshd_config; else printf '\\nPermitRootLogin yes\\n' >> /etc/ssh/sshd_config; fi; if grep -q '^PasswordAuthentication ' /etc/ssh/sshd_config; then sed -i 's/^PasswordAuthentication .*/PasswordAuthentication no/' /etc/ssh/sshd_config; else printf '\\nPasswordAuthentication no\\n' >> /etc/ssh/sshd_config; fi; fi; systemctl reload sshd 2>/dev/null || systemctl reload ssh 2>/dev/null || rc-service sshd reload 2>/dev/null || true"]
	EOF
	cloud-localds "$vm/seed.img" "$vm/user-data"
	wait_ssh() {
		local deadline=$((SECONDS + 420))
		until vssh true 2>/dev/null; do
			[ "$SECONDS" -lt "$deadline" ] || return 1
			sleep 5
		done
	}
	local status=0 phase boot_id qemu_pid attempt
	: > "$out/phases.txt"
	echo "matrix: [$name] booting (ssh port $port)" >&2
	start_vm() {
		local serial_log=$1
		qemu-system-x86_64 -machine q35,accel=kvm -cpu host -smp "$CPUS" -m "$MEMORY_MIB" \
			-drive "file=$vm/disk.qcow2,if=virtio,format=qcow2" \
			-drive "file=$vm/seed.img,if=virtio,format=raw,readonly=on" \
			-netdev "user,id=net0,hostfwd=tcp:127.0.0.1:$port-:22" -device virtio-net-pci,netdev=net0 \
			-device virtio-rng-pci -display none -serial "file:$serial_log" \
			-daemonize -pidfile "$vm/qemu.pid"
	}
	start_vm "$out/console.log"
	if ! wait_ssh; then
		echo "boot FAIL" >> "$out/phases.txt"
		status=1
	else
		vssh 'if command -v cloud-init >/dev/null; then cloud-init status --wait >/dev/null; fi; mkdir -p /root/veloos-matrix'
		scp "${ssh_opts[@]}" -P "$port" -rq "$payload"/. root@127.0.0.1:/root/veloos-matrix/
		for phase in $PHASES; do
			if ! phase_applies "$name" "$phase"; then
				echo "$phase n/a" >> "$out/phases.txt"
				continue
			fi
			echo "matrix: [$name] $phase" >&2
			if [ "$phase" = powercut ]; then
				if ! grep -qx 'service PASS' "$out/phases.txt"; then
					echo "powercut FAIL: requires a passed service phase" >> "$out/phases.txt"
					status=1
					break
				fi
				boot_id=$(vssh cat /proc/sys/kernel/random/boot_id)
				qemu_pid=$(cat "$vm/qemu.pid")
				if ! kill -KILL "$qemu_pid" 2>/dev/null; then
					echo "powercut FAIL: could not stop the QEMU process" >> "$out/phases.txt"
					status=1
					break
				fi
				for attempt in $(seq 1 30); do
					kill -0 "$qemu_pid" 2>/dev/null || break
					sleep 1
				done
				if kill -0 "$qemu_pid" 2>/dev/null; then
					echo "powercut FAIL: QEMU did not stop" >> "$out/phases.txt"
					status=1
					break
				fi
				if ! start_vm "$out/powercut-console.log"; then
					echo "powercut FAIL: QEMU did not restart" >> "$out/phases.txt"
					status=1
					break
				fi
				if wait_ssh && [ "$(vssh cat /proc/sys/kernel/random/boot_id)" != "$boot_id" ]; then
					echo "powercut PASS" >> "$out/phases.txt"
				else
					echo "powercut FAIL" >> "$out/phases.txt"
					status=1
					break
				fi
				continue
			fi
			if [ "$phase" = reboot ]; then
				boot_id=$(vssh cat /proc/sys/kernel/random/boot_id)
				vssh 'sync; (sleep 1; reboot) >/dev/null 2>&1 &' || true
				sleep 15
				if wait_ssh && [ "$(vssh cat /proc/sys/kernel/random/boot_id)" != "$boot_id" ]; then
					echo "reboot PASS" >> "$out/phases.txt"
				else
					echo "reboot FAIL" >> "$out/phases.txt"
					status=1
					break
				fi
				continue
			fi
			if vssh "env $GUEST_ENV sh /root/veloos-matrix/guest.sh $phase $kind" > "$out/$phase.log" 2>&1; then
				echo "$phase PASS" >> "$out/phases.txt"
			else
				echo "$phase FAIL" >> "$out/phases.txt"
				status=1
				# Later phases depend on install and service.
				case "$phase" in install | service | backup-restore) break ;; esac
			fi
		done
		vssh 'journalctl -b -u containerd -u velod --no-pager 2>/dev/null || cat /var/log/containerd.log 2>/dev/null' \
			> "$out/services.log" 2>&1 || true
		vssh 'tar -C /root -cf - veloos-results 2>/dev/null' | tar -C "$out" -xf - 2>/dev/null || true
	fi
	if [ "$KEEP_VM" = 1 ]; then
		echo "matrix: [$name] kept running: ssh -i $work/id_ed25519 -p $port root@127.0.0.1" >&2
	else
		kill "$(cat "$vm/qemu.pid")" 2>/dev/null || true
		rm -f "$vm/disk.qcow2"
	fi
	echo "matrix: [$name] $([ "$status" = 0 ] && echo PASS || echo FAIL)" >&2
	return "$status"
}

declare -A job_name
for name in "${selected[@]}"; do
	while [ "$(jobs -rp | wc -l)" -ge "$JOBS" ]; do wait -n || true; done
	run_vm "$name" &
	job_name[$!]=$name
done
overall=0
for pid in "${!job_name[@]}"; do
	wait "$pid" || overall=1
done

{
	echo "# VeloOS distribution matrix"
	echo
	echo "Version $VERSION, containerd $CONTAINERD_VERSION, runc $RUNC_VERSION, $(date -u +%Y-%m-%dT%H:%MZ)"
	echo
	echo "| Distribution | Package | $(echo boot $PHASES | sed 's/ / | /g') |"
	echo "|---|---|$(for _ in boot $PHASES; do printf -- '---|'; done)"
	for name in "${selected[@]}"; do
		row="| $name | ${package_kind[$name]} |"
		for phase in boot $PHASES; do
			result=$(awk -v p="$phase" '$1 == p { print $2 }' "$RESULTS_DIR/$name/phases.txt" 2>/dev/null)
			if [ "$phase" = boot ] && [ -z "$result" ] && [ -s "$RESULTS_DIR/$name/phases.txt" ]; then
				result=PASS
			fi
			row="$row ${result:--} |"
		done
		echo "$row"
	done
} > "$RESULTS_DIR/summary.md"
cat "$RESULTS_DIR/summary.md"
echo "matrix: logs in $RESULTS_DIR" >&2
exit "$overall"
