#!/bin/sh
# Runs one phase of the distribution matrix inside a test VM, as root.
# test/vm/matrix.sh copies this directory to /root/veloos-matrix and calls:
#   install   upstream containerd/runc, prerequisites and the VeloOS package
#   check     velod check
#   live      opt-in live Go test suites (velod service not running)
#   service   init, start the service, start a restart=always container, footprint
#   footprint-long  gate idle memory: containerd+velod <90 MiB, velod <40 MiB with 10 containers
#   selinux-audit  fail on any AVC record since install; the workload runs as container_t
#   backup-restore  restore the data directory and verify a managed-volume file
#   verify    after a reboot: services are back and the container is running again
#   powercut-prep    start a restart=always volume writer before matrix.sh cuts power
#   powercut-verify  after the cut: services, workloads, volume data and lifecycle recover
#   interrupted-ops  SIGKILL velod during mutations; state converges without leaks
#   upgrade   README upgrade to the release in upgrade/ with data and workloads kept
#   rollback  back to the release in artifacts/ with data and workloads kept
#   host-firewall  firewalld (RHEL/Fedora/SUSE) or ufw (Debian/Ubuntu) start, reload and restart
#   workload  50 containers with volume writers: latency under load, then a soak
#             (WORKLOAD_CONTAINERS, SOAK_SECONDS, IDLE_WRITE_SECONDS, LATENCY_ROUNDS
#             can be passed with matrix.sh GUEST_ENV)
set -eu

phase=${1:?phase}
package=${2:-}
dir=/root/veloos-matrix
results=/root/veloos-results
password_file=/root/veloos-admin.pw
installed_at_file=/root/veloos-installed-at
session_dir=/root/.config/veloos-matrix
session=$session_dir/session.json
mkdir -p "$results" "$session_dir"
chmod 0700 "$session_dir"
cd "$dir"

log() { echo "guest[$phase]: $*"; }

os_ids=$(. /etc/os-release && echo "${ID:-} ${ID_LIKE:-}")
if [ -d /run/systemd/system ]; then
	init=systemd
elif command -v openrc-run >/dev/null 2>&1 || [ -x /sbin/openrc-run ]; then
	init=openrc
else
	echo "unsupported init system" >&2
	exit 1
fi

package_install_once() {
	for id in $os_ids; do
		case "$id" in
			debian | ubuntu) DEBIAN_FRONTEND=noninteractive apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -y -q "$@"; return ;;
			rhel | fedora | centos) dnf install -y -q "$@"; return ;;
			suse | opensuse*) zypper --non-interactive install --no-recommends "$@"; return ;;
			arch) pacman -Sy --noconfirm --needed "$@"; return ;;
			alpine) apk add --no-cache "$@"; return ;;
		esac
	done
	echo "no known package manager for: $os_ids" >&2
	return 1
}

# Distribution mirrors sometimes fail for a moment, so try three times.
package_install() {
	install_attempt=1
	until package_install_once "$@"; do
		[ "$install_attempt" -lt 3 ] || return 1
		echo "installing $* failed; retrying in 15 s (attempt $install_attempt of 3)" >&2
		install_attempt=$((install_attempt + 1))
		sleep 15
	done
}

service_enable_start() {
	if [ "$init" = systemd ]; then
		systemctl daemon-reload
		systemctl enable --now "$1"
	else
		rc-update add "$1" default
		rc-service "$1" start
	fi
}

service_stop() {
	if [ "$init" = systemd ]; then systemctl stop "$1"; else rc-service "$1" stop; fi
}

service_start() {
	if [ "$init" = systemd ]; then systemctl start "$1"; else rc-service "$1" start; fi
}

service_active() {
	if [ "$init" = systemd ]; then
		systemctl is-active --quiet "$1"
	else
		rc-service "$1" status >/dev/null 2>&1
	fi
}

ctl() { veloctl --server http://127.0.0.1:8080 --session-file "$session" "$@"; }

login() {
	ctl login --username admin --password-stdin < "$password_file" >/dev/null
}

wait_for_api() {
	attempt=0
	until curl -fsS -o /dev/null http://127.0.0.1:8080/ 2>/dev/null; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 60 ] || { echo "velod API did not become ready" >&2; return 1; }
		sleep 2
	done
	login
}

volume_mount_arg() {
	mount_arg="type=volume,source=$1,target=/data"
	if [ -r /sys/fs/selinux/enforce ] && [ "$(cat /sys/fs/selinux/enforce)" = 1 ]; then
		mount_arg="$mount_arg,selinux=shared"
	fi
	echo "$mount_arg"
}

wait_running() {
	attempt=0
	until ctl --output json container list | tr -d ' \n' | grep -q "\"id\":\"$1\"[^}]*\"status\":\"running\""; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt "${2:-30}" ] || { ctl container list; echo "$1 is not running" >&2; return 1; }
		sleep 2
	done
}

container_names() {
	ctl --output json container list | tr -d ' \n' | grep -o '"id":"[^"]*"' | sort
}

last_velod_kill_file=/root/veloos-last-velod-kill

# SIGKILL velod and wait until the init system has started a new instance and
# the API answers again. OpenRC's supervise-daemon gives up on the 6th exit
# within 60 s of the first (respawn_max=5, respawn_period=60 in
# packaging/openrc/velod), so kills there are spaced at least 13 s apart,
# also across phases.
kill_velod_and_wait() {
	if [ "$init" = openrc ]; then
		last_velod_kill=$(cat "$last_velod_kill_file" 2>/dev/null || echo 0)
		wait_seconds=$((last_velod_kill + 13 - $(date +%s)))
		[ "$wait_seconds" -le 0 ] || sleep "$wait_seconds"
	fi
	date +%s > "$last_velod_kill_file"
	if [ "$init" = systemd ]; then
		restarts=$(systemctl show --property=NRestarts --value velod)
		case "$restarts" in ''|*[!0-9]*) echo "could not read velod restart count" >&2; return 1 ;; esac
		pid=$(systemctl show --property=MainPID --value velod)
		case "$pid" in ''|0|*[!0-9]*) echo "could not read velod main PID" >&2; return 1 ;; esac
		kill -KILL "$pid"
		attempt=0
		while :; do
			current=$(systemctl show --property=NRestarts --value velod)
			case "$current" in ''|*[!0-9]*) echo "could not read velod restart count" >&2; return 1 ;; esac
			[ "$current" -gt "$restarts" ] && break
			attempt=$((attempt + 1))
			[ "$attempt" -lt 60 ] || { echo "systemd did not restart velod after SIGKILL" >&2; return 1; }
			sleep 1
		done
	else
		pid=$(pgrep -xo velod) || { echo "could not find velod PID" >&2; return 1; }
		kill -KILL "$pid"
		attempt=0
		while :; do
			current=$(pgrep -xo velod || true)
			[ -n "$current" ] && [ "$current" != "$pid" ] && break
			attempt=$((attempt + 1))
			[ "$attempt" -lt 60 ] || { echo "OpenRC did not restart velod after SIGKILL" >&2; return 1; }
			sleep 1
		done
	fi
	wait_for_api
}

recover_after_daemon_crash() {
	log "testing daemon crash recovery"
	kill_velod_and_wait
	wait_running matrix-keepalive
	ctl container list
}

capture_selinux_audit() {
	[ -r /sys/fs/selinux/enforce ] && [ "$(cat /sys/fs/selinux/enforce)" = 1 ] ||
		{ echo "SELinux must be enforcing for this phase" >&2; return 1; }
	command -v ausearch >/dev/null 2>&1 || {
		echo "ausearch is required to capture SELinux AVC records" >&2
		return 1
	}
	audit_file=$results/selinux-avc.log
	error_file=$results/ausearch.err
	[ -s "$installed_at_file" ] || { echo "$installed_at_file is missing; run the install phase first" >&2; return 1; }
	# ausearch parses -ts with the LC_TIME format that wrote the timestamp.
	# shellcheck disable=SC2046
	if LC_ALL=C ausearch -m AVC -ts $(cat "$installed_at_file") -i > "$audit_file" 2> "$error_file"; then
		avc_count=$(grep -c '^type=AVC' "$audit_file" || true)
		cat "$audit_file" >&2
		echo "$avc_count SELinux AVC records since VeloOS was installed" >&2
		return 1
	else
		status=$?
		if [ "$status" -eq 1 ] && grep -qx '<no matches>' "$error_file" &&
			! grep -qv '^<no matches>$' "$error_file"; then
			echo "No AVC records found." > "$audit_file"
		else
			cat "$error_file" >&2
			echo "ausearch failed with status $status" >&2
			return "$status"
		fi
	fi
	rm -f "$error_file"
	keepalive_pid=$(task_pid matrix-keepalive)
	[ -n "$keepalive_pid" ] || { echo "matrix-keepalive is not running; cannot check its SELinux label" >&2; return 1; }
	keepalive_label=$(tr -d '\0' < "/proc/$keepalive_pid/attr/current")
	{
		echo "SELinux: $(getenforce 2>/dev/null || echo "enforce=$(cat /sys/fs/selinux/enforce)")"
		echo "matrix-keepalive (PID $keepalive_pid): $keepalive_label"
		echo
		ps -e -o label,pid,comm | awk 'NR == 1 || /velod|containerd|container_t/'
	} > "$results/selinux-labels.txt"
	case "$keepalive_label" in
		*:container_t:*) ;;
		*) echo "matrix-keepalive runs as $keepalive_label, not container_t" >&2; return 1 ;;
	esac
	log "no SELinux AVC records since VeloOS was installed; matrix-keepalive runs as $keepalive_label"
}

test_backup_restore() {
	log "testing data-directory backup and restore"
	mount_arg='type=volume,source=matrix-backup,target=/data'
	if [ -r /sys/fs/selinux/enforce ] && [ "$(cat /sys/fs/selinux/enforce)" = 1 ]; then
		mount_arg="$mount_arg,selinux=shared"
	fi
	ctl volume create matrix-backup --size-mib 32
	ctl container run matrix-volume-writer --image docker.io/library/busybox:1.37 \
		--network none --mount "$mount_arg" -- sh -c 'printf backup-marker > /data/marker && test "$(cat /data/marker)" = backup-marker && echo volume-written'
	attempt=0
	until ctl container logs matrix-volume-writer | grep -qx volume-written; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { ctl container inspect matrix-volume-writer; ctl container logs matrix-volume-writer; echo "volume writer did not verify its data" >&2; return 1; }
		sleep 1
	done
	attempt=0
	while ctl --output json container list | tr -d ' \n' | grep -q '"id":"matrix-volume-writer"[^}]*"status":"running"'; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { ctl container inspect matrix-volume-writer; echo "volume writer did not exit" >&2; return 1; }
		sleep 1
	done
	ctl container delete matrix-volume-writer
	ctl container stop matrix-keepalive
	service_stop velod
	sync
	# README "Backup and restore": archive with volumes still mounted, then
	# unmount every managed volume before replacing the directory.
	tar --sparse --xattrs --acls -cpf /root/veloos-backup.tar -C /var/lib veloos
	awk '$2 ~ "^/var/lib/veloos/storage/mounts/" { print $2 }' /proc/mounts | xargs -r umount
	mv /var/lib/veloos /root/veloos-before-restore
	tar --sparse --xattrs --acls -xpf /root/veloos-backup.tar -C /var/lib
	service_start velod
	wait_for_api
	ctl volume inspect matrix-backup
	ctl container run matrix-volume-reader --image docker.io/library/busybox:1.37 \
		--network none --mount "$mount_arg" -- sh -c '[ "$(cat /data/marker)" = backup-marker ]'
	attempt=0
	while :; do
		reader=$(ctl container inspect matrix-volume-reader)
		if printf '%s' "$reader" | grep -q '"status": "stopped"' &&
			printf '%s' "$reader" | grep -q '"exit_code": 0'; then
			break
		fi
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { printf '%s\n' "$reader"; echo "restored volume marker did not match" >&2; return 1; }
		sleep 1
	done
	attempt=0
	while ctl --output json container list | tr -d ' \n' | grep -q '"id":"matrix-volume-reader"[^}]*"status":"running"'; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { ctl container inspect matrix-volume-reader; echo "volume reader did not exit" >&2; return 1; }
		sleep 1
	done
	if ! ctl --output json container list | tr -d ' \n' | grep -q '"id":"matrix-keepalive"[^}]*"status":"running"'; then
		ctl container start matrix-keepalive
	fi
	ctl container list
}

# Before the virtual power cut: a restart=always container appends to a managed
# volume continuously, after an fsynced marker that must survive the cut.
prepare_powercut() {
	log "preparing the power-cut workload"
	ctl volume create matrix-power --size-mib 64
	ctl container run matrix-power-writer --image docker.io/library/busybox:1.37 \
		--network default --restart always --mount "$(volume_mount_arg matrix-power)" -- \
		sh -c 'while :; do dd if=/dev/urandom of=/data/churn bs=64k count=16 conv=fsync 2>/dev/null; date +%s >> /data/counter; sleep 1; done'
	wait_running matrix-power-writer
	ctl exec matrix-power-writer -- sh -c 'printf committed-before-cut > /data/committed && sync'
	[ "$(ctl exec matrix-power-writer -- cat /data/committed)" = committed-before-cut ] ||
		{ echo "could not write the power-cut marker" >&2; return 1; }
	attempt=0
	until [ "$(ctl exec matrix-power-writer -- sh -c 'wc -l < /data/counter')" -ge 5 ]; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { echo "the writer is not writing to its volume" >&2; return 1; }
		sleep 1
	done
	container_names > "$results/powercut-containers-before.txt"
	ctl container list
	ctl volume list
	# Unsynced test evidence would be lost by the power cut like any other data.
	sync
}

verify_after_powercut() {
	log "verifying recovery after the power cut"
	for service in containerd velod; do
		attempt=0
		until service_active "$service"; do
			attempt=$((attempt + 1))
			[ "$attempt" -lt 60 ] || { echo "$service is not running after the power cut" >&2; return 1; }
			sleep 1
		done
	done
	wait_for_api
	wait_running matrix-keepalive 60
	wait_running matrix-power-writer 60
	container_names > "$results/powercut-containers-after.txt"
	inventory_before=$(cat "$results/powercut-containers-before.txt")
	inventory_after=$(cat "$results/powercut-containers-after.txt")
	[ "$inventory_before" = "$inventory_after" ] ||
		{ printf 'before:\n%s\nafter:\n%s\n' "$inventory_before" "$inventory_after" >&2; echo "container inventory changed across the power cut" >&2; return 1; }
	ctl --output json volume inspect matrix-power | tr -d ' \n' | grep -q '"status":"ready"' ||
		{ ctl volume inspect matrix-power; echo "matrix-power is not ready after the power cut" >&2; return 1; }
	[ "$(ctl exec matrix-power-writer -- cat /data/committed)" = committed-before-cut ] ||
		{ echo "the fsynced marker did not survive the power cut" >&2; return 1; }
	before=$(ctl exec matrix-power-writer -- sh -c 'wc -l < /data/counter')
	sleep 4
	after=$(ctl exec matrix-power-writer -- sh -c 'wc -l < /data/counter')
	[ "$after" -gt "$before" ] || { echo "the writer stopped writing after the power cut" >&2; return 1; }
	if dmesg | grep -E 'EXT4-fs (error|warning).*loop' >&2; then
		echo "the kernel reported ext4 errors on a VeloOS volume" >&2
		return 1
	fi
	ctl container run matrix-power-check --image docker.io/library/busybox:1.37 --network default -- true
	attempt=0
	until ctl container inspect matrix-power-check | grep -q '"status": "stopped"'; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { ctl container inspect matrix-power-check; echo "a new container did not run after the power cut" >&2; return 1; }
		sleep 1
	done
	ctl container delete matrix-power-check
	ctl container list
	ctl volume list
}

int_image=docker.io/library/busybox:1.37
# Exits promptly on SIGTERM, so graceful stops take about a second.
int_quick='trap "exit 0" TERM; while :; do sleep 1; done'

container_exists() { container_names | grep -qx "\"id\":\"$1\""; }

volume_names() {
	ctl --output json volume list | tr -d ' \n' | grep -o '"name":"[^"]*"' | cut -d'"' -f4 | sort
}

network_names() {
	ctl --output json network list | tr -d ' \n' | grep -o '"name":"[^"]*"' | cut -d'"' -f4 | sort
}

# Runs a veloctl command in the background, SIGKILLs velod after a delay and
# waits for the restarted API. The command may succeed, fail or never return
# a response; the converge_* functions then check the resulting state.
interrupt() {
	delay=$1
	shift
	log "SIGKILL velod ${delay}s into: $*"
	ctl "$@" > "$results/interrupted-command.log" 2>&1 &
	command_pid=$!
	sleep "$delay"
	kill_velod_and_wait
	wait "$command_pid" || true
}

# Whatever an interrupted operation left behind, the container must be
# startable, stoppable and deletable, and its name reusable without old logs.
converge_container() {
	container_name=$1
	if container_exists "$container_name"; then
		ctl container start "$container_name" >/dev/null 2>&1 || true
		wait_running "$container_name" || { ctl container inspect "$container_name"; echo "$container_name cannot be started after the interruption" >&2; return 1; }
		ctl container stop "$container_name"
		ctl container delete "$container_name" || { ctl container inspect "$container_name"; echo "$container_name cannot be deleted after the interruption" >&2; return 1; }
	fi
	! container_exists "$container_name" || { echo "$container_name still exists after delete" >&2; return 1; }
	ctl container run "$container_name" --image "$int_image" --network "${2:-default}" -- sh -c "echo fresh-generation; $int_quick" >/dev/null
	wait_running "$container_name"
	if ctl container logs "$container_name" | grep -q old-generation; then
		echo "$container_name shows logs of a deleted container with the same name" >&2
		return 1
	fi
	ctl container stop "$container_name"
	ctl container delete "$container_name"
	! container_exists "$container_name" || { echo "$container_name still exists after the second delete" >&2; return 1; }
}

converge_network() {
	network_name=$1
	if network_names | grep -qx "$network_name"; then
		converge_container int-net-user "$network_name"
		ctl network delete "$network_name" || { ctl network inspect "$network_name"; echo "$network_name cannot be deleted after the interruption" >&2; return 1; }
	fi
	ctl network create "$network_name" --subnet 10.199.0.0/24
	converge_container int-net-user "$network_name"
	ctl network delete "$network_name"
	! network_names | grep -qx "$network_name" || { echo "network $network_name still exists after delete" >&2; return 1; }
}

# Runs a one-shot container with VOLUME at /data and requires exit code 0.
run_once() {
	ctl container run "$1" --image "$int_image" --network none --mount "$(volume_mount_arg "$2")" -- sh -c "$3" >/dev/null
	attempt=0
	until ctl container inspect "$1" | grep -q '"status": "stopped"'; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { ctl container inspect "$1"; echo "$1 did not finish" >&2; return 1; }
		sleep 1
	done
	ctl container inspect "$1" | grep -q '"exit_code": 0' ||
		{ ctl container inspect "$1"; ctl container logs "$1"; echo "$1 failed on volume $2" >&2; return 1; }
	ctl container delete "$1"
}

use_volume() {
	run_once int-vol-user "$1" 'echo data > /data/check && sync && [ "$(cat /data/check)" = data ]'
}

# Growth runs on the mounted filesystem, which the kernel keeps consistent, so
# after any interruption the volume must be ready with its data, at either
# size, and the resize must then complete.
converge_grown_volume() {
	volume_name=$1
	status=$(ctl --output json volume inspect "$volume_name" | tr -d ' \n' | sed -n 's/.*"status":"\([^"]*\)".*/\1/p')
	size=$(ctl --output json volume inspect "$volume_name" | tr -d ' \n' | sed -n 's/.*"size_mib":\([0-9]*\).*/\1/p')
	log "volume $volume_name after the interruption: ${status:-unknown}, ${size:-unknown} MiB"
	[ "$status" = ready ] || { ctl volume inspect "$volume_name"; echo "volume $volume_name is not ready after an interrupted resize" >&2; return 1; }
	case "$size" in 64 | 512) ;; *) echo "volume $volume_name has unexpected size $size MiB" >&2; return 1 ;; esac
	run_once int-vol-user "$volume_name" '[ "$(cat /data/kept)" = kept ]' ||
		{ echo "volume $volume_name lost data in an interrupted resize" >&2; return 1; }
	ctl volume resize "$volume_name" --size-mib 512
	run_once int-vol-user "$volume_name" '[ "$(df -P -m /data | awk "NR == 2 { print \$2 }")" -gt 400 ] && [ "$(cat /data/kept)" = kept ]' ||
		{ echo "volume $volume_name did not grow after an interrupted resize" >&2; return 1; }
	converge_volume "$volume_name"
}

converge_volume() {
	volume_name=$1
	if volume_names | grep -qx "$volume_name"; then
		status=$(ctl --output json volume inspect "$volume_name" | tr -d ' \n' | sed -n 's/.*"status":"\([^"]*\)".*/\1/p')
		log "volume $volume_name after the interruption: ${status:-unknown}"
		[ "$status" != ready ] || use_volume "$volume_name"
		ctl volume delete "$volume_name" || { ctl volume inspect "$volume_name"; echo "volume $volume_name cannot be deleted after the interruption" >&2; return 1; }
	fi
	! volume_names | grep -qx "$volume_name" || { echo "volume $volume_name still exists after delete" >&2; return 1; }
	ctl volume create "$volume_name" --size-mib 64
	use_volume "$volume_name"
	ctl volume delete "$volume_name"
}

# After all interruptions only matrix-keepalive (default network) is running
# and only the default network exists: host state must match exactly.
check_no_leaks() {
	log "checking for leaked host and containerd state"
	problems=0
	managed=$(container_names | cut -d'"' -f4)
	expected_veths=
	for name in $(ctl --output json container list | tr -d ' \n' | grep -o '"id":"[^"]*"[^}]*"status":"running"' | cut -d'"' -f4); do
		ctl --output json container inspect "$name" | tr -d ' \n' | grep -q '"network":"none"' && continue
		expected_veths="$expected_veths veth$(printf %s "$name" | sha256sum | cut -c1-10)"
	done
	expected_veths=$(echo $expected_veths | tr ' ' '\n' | sort)
	actual_veths=$(ls /sys/class/net | grep -E '^veth[0-9a-f]{10}$' | sort || true)
	[ "$actual_veths" = "$expected_veths" ] ||
		{ echo "host veths: expected [$expected_veths] got [$actual_veths]" >&2; problems=1; }
	expected_bridges=$(ctl --output json network list | tr -d ' \n' | grep -o '"bridge":"[^"]*"' | cut -d'"' -f4 | sort)
	actual_bridges=$(for path in /sys/class/net/velo*; do [ -d "$path/bridge" ] && basename "$path"; done | grep -E '^velo[0-9]+$' | sort || true)
	[ "$actual_bridges" = "$expected_bridges" ] ||
		{ echo "host bridges: expected [$expected_bridges] got [$actual_bridges]" >&2; problems=1; }
	for holder in $(grep -o '"[0-9.]*":"[^"]*"' /run/veloos/network/ipam.json 2>/dev/null | cut -d'"' -f4 | grep -v '^[0-9.]*$' | sort -u); do
		echo "$managed" | grep -qx "$holder" || { echo "IP address held by missing container $holder" >&2; problems=1; }
	done
	containerd_ids=$(ctr -n veloos containers ls -q | sort)
	[ "$containerd_ids" = "$(echo "$managed" | sort)" ] ||
		{ echo "containerd containers [$containerd_ids] differ from VeloOS [$managed]" >&2; problems=1; }
	for path in /var/lib/veloos/containers/*/; do
		[ -d "$path" ] || continue
		name=$(basename "$path")
		[ "$name" = volumes ] && continue
		echo "$managed" | grep -qx "$name" || { echo "leftover state directory $path" >&2; problems=1; }
	done
	for path in /var/lib/veloos/logs/*.log*; do
		[ -e "$path" ] || continue
		name=$(basename "$path" | sed 's/\.log.*$//')
		echo "$managed" | grep -qx "$name" || { echo "leftover log file $path" >&2; problems=1; }
	done
	volumes=$(volume_names)
	images=$(ls /var/lib/veloos/storage/images 2>/dev/null | sed -n 's/\.ext4$//p' | sort)
	[ "$images" = "$volumes" ] || { echo "volume images [$images] differ from volumes [$volumes]" >&2; problems=1; }
	markers=$(ls /var/lib/veloos/storage/images 2>/dev/null | grep -v '\.ext4$' || true)
	[ -z "$markers" ] || { echo "unexpected files in the volume image directory: $markers" >&2; problems=1; }
	mounted=$(awk '$2 ~ "^/var/lib/veloos/storage/mounts/" { sub(".*/", "", $2); print $2 }' /proc/mounts | sort)
	[ "$mounted" = "$volumes" ] || { echo "volume mounts [$mounted] differ from volumes [$volumes]" >&2; problems=1; }
	loops=$(cat /sys/block/loop*/loop/backing_file 2>/dev/null | grep -c '^/var/lib/veloos/storage/images/' || true)
	[ "$loops" -eq "$(echo "$volumes" | grep -c .)" ] || { echo "$loops loop devices for volumes [$volumes]" >&2; problems=1; }
	{
		echo "containerd leases:"; ctr -n veloos leases ls
		echo "containerd snapshots:"; ctr -n veloos snapshots ls
		echo "ipam:"; cat /run/veloos/network/ipam.json 2>/dev/null || true
	} > "$results/${1:-interrupted-ops}-state.txt" 2>&1
	[ "$problems" -eq 0 ]
}

test_interrupted_operations() {
	log "testing SIGKILL of velod during mutations"
	for delay in 0.05 0.15 0.3 0.6 1.2; do
		interrupt "$delay" container run int-run --image "$int_image" --network default -- sh -c "$int_quick"
		converge_container int-run
	done
	for delay in 0.5 3 7; do
		ctl container run int-stop --image "$int_image" --network default -- sleep 3600 >/dev/null
		wait_running int-stop
		interrupt "$delay" container stop int-stop
		converge_container int-stop
	done
	for delay in 0.1 0.4 0.8; do
		ctl container run int-restart --image "$int_image" --network default -- sh -c "$int_quick" >/dev/null
		wait_running int-restart
		interrupt "$delay" container restart int-restart
		converge_container int-restart
	done
	for delay in 0.02 0.05 0.1 0.2; do
		ctl container run int-delete --image "$int_image" --network default -- sh -c "echo old-generation; $int_quick" >/dev/null
		wait_running int-delete
		ctl container stop int-delete
		interrupt "$delay" container delete int-delete
		converge_container int-delete
	done
	for delay in 0.02 0.05 0.1 0.3; do
		interrupt "$delay" network create int-net --subnet 10.199.0.0/24
		converge_network int-net
	done
	for delay in 0.02 0.05 0.1 0.3; do
		ctl network create int-net --subnet 10.199.0.0/24
		interrupt "$delay" network delete int-net
		converge_network int-net
	done
	for delay in 0.05 0.2 0.5 1; do
		interrupt "$delay" volume create int-vol --size-mib 256
		converge_volume int-vol
	done
	for delay in 0.02 0.05 0.1 0.2 0.5; do
		ctl volume create int-vol --size-mib 64
		run_once int-vol-user int-vol 'echo kept > /data/kept && sync'
		interrupt "$delay" volume resize int-vol --size-mib 512
		converge_grown_volume int-vol
	done
	for delay in 0.02 0.1 0.3; do
		ctl volume create int-vol --size-mib 64
		interrupt "$delay" volume delete int-vol
		converge_volume int-vol
	done
	wait_running matrix-keepalive
	check_no_leaks
	ctl container list
}

task_pid() {
	ctr -n veloos tasks ls | awk -v id="$1" '$1 == id { print $2 }'
}

install_package() {
	case "$package" in
		deb) dpkg -i "$1"/veloos_*.deb ;;
		rpm) rpm --nosignature -Uvh ${2:-} "$1"/veloos-*.rpm ;;
		tar)
			rm -rf veloos-tar && mkdir veloos-tar
			tar -xzf "$1"/veloos-*-linux-amd64.tar.gz -C veloos-tar
			sh veloos-tar/veloos-*/install.sh
			;;
		*) echo "unknown package kind '$package'" >&2; exit 2 ;;
	esac
}

# Checks the installed release and that data and a running workload survived.
verify_release() {
	release=$1
	[ "$(velod version)" = "velod $release" ] || { echo "velod reports $(velod version), expected $release" >&2; return 1; }
	[ "$(veloctl version)" = "veloctl $release" ] || { echo "veloctl reports $(veloctl version), expected $release" >&2; return 1; }
	attempt=0
	until service_active velod; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 60 ] || { echo "velod is not running" >&2; return 1; }
		sleep 1
	done
	wait_for_api
	ctl --output json runtime | tr -d ' \n' | grep -q "\"velod_version\":\"$release\"" ||
		{ ctl runtime; echo "the API does not report velod $release" >&2; return 1; }
	wait_running matrix-keepalive
	[ "$(task_pid matrix-keepalive)" = "$2" ] ||
		{ echo "matrix-keepalive was restarted (PID $2 -> $(task_pid matrix-keepalive))" >&2; return 1; }
	network_names | grep -qx matrix-upgrade-net || { echo "matrix-upgrade-net is missing" >&2; return 1; }
	run_once matrix-upgrade-reader matrix-upgrade '[ "$(cat /data/marker)" = upgrade-marker ]'
	ctl container run matrix-upgrade-check --image "$int_image" --network matrix-upgrade-net -- true >/dev/null
	attempt=0
	until ctl container inspect matrix-upgrade-check | grep -q '"status": "stopped"'; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { ctl container inspect matrix-upgrade-check; echo "a new container did not run on $release" >&2; return 1; }
		sleep 1
	done
	ctl container delete matrix-upgrade-check
	ctl container list
}

# README "Upgrade": stop velod, flush, back up the data directory, install the
# new package and start velod. Running containers are not stopped.
test_upgrade() {
	from=$(cat expected-version)
	to=$(cat upgrade-version)
	[ "$from" != "$to" ] || { echo "upgrade needs two different releases" >&2; return 1; }
	[ "$(velod version)" = "velod $from" ] || { echo "expected $from before the upgrade" >&2; return 1; }
	log "upgrading $from to $to"
	ctl volume create matrix-upgrade --size-mib 32
	run_once matrix-upgrade-writer matrix-upgrade 'printf upgrade-marker > /data/marker && sync'
	ctl network create matrix-upgrade-net --subnet 10.198.0.0/24
	wait_running matrix-keepalive
	keepalive_pid=$(task_pid matrix-keepalive)
	service_stop velod
	sync
	tar --sparse --xattrs --acls -cpf /root/veloos-upgrade-backup.tar -C /var/lib veloos
	install_package upgrade
	service_start velod
	verify_release "$to" "$keepalive_pid"
}

# Rollback to the previous release. Packages are installed while velod runs, so
# their scripts must restart it; the tarball installer is used with velod stopped.
test_rollback() {
	from=$(cat upgrade-version)
	to=$(cat expected-version)
	[ "$(velod version)" = "velod $from" ] || { echo "expected $from before the rollback" >&2; return 1; }
	log "rolling back $from to $to"
	keepalive_pid=$(task_pid matrix-keepalive)
	case "$package" in
		deb | rpm)
			old_pid=$(pgrep -xo velod)
			install_package artifacts --oldpackage
			[ "$(pgrep -xo velod || true)" != "$old_pid" ] || { echo "the package did not restart velod" >&2; return 1; }
			;;
		tar)
			service_stop velod
			install_package artifacts
			service_start velod
			;;
	esac
	verify_release "$to" "$keepalive_pid"
}

fw_client=veloos-fwclient
fw_port=18080
fw_token=veloos-firewall-$$

# A network namespace behind a veth pair plays an external client: its
# traffic arrives on a host interface that no firewall zone or rule trusts, so
# published-port traffic crosses the host's FORWARD path like LAN traffic.
start_external_client() {
	ip netns add "$fw_client"
	ip link add fwhost0 type veth peer name fwclient0
	ip link set fwclient0 netns "$fw_client"
	ip addr add 192.168.250.1/30 dev fwhost0
	ip link set fwhost0 up
	ip -n "$fw_client" addr add 192.168.250.2/30 dev fwclient0
	ip -n "$fw_client" link set fwclient0 up
	ip -n "$fw_client" link set lo up
	ctl container run fw-web --image docker.io/library/busybox:1.37 --network default \
		--publish "$fw_port:80" -- sh -c "mkdir -p /www && echo $fw_token > /www/index.html && exec httpd -f -p 80 -h /www"
	wait_running fw-web
}

stop_external_client() {
	ctl container stop fw-web
	ctl container delete fw-web
	ip netns delete "$fw_client"
	ip link delete fwhost0 2>/dev/null || true
}

# Inbound: the external client reaches the published port. Outbound: the
# container reaches the internet by name. VeloOS's own table must be intact.
check_container_traffic() {
	nft list table ip veloos >/dev/null || { echo "VeloOS nftables table is missing ($1)" >&2; return 1; }
	reply=$(ip netns exec "$fw_client" curl -fsS --max-time 5 "http://192.168.250.1:$fw_port/") ||
		{ echo "published port did not answer the external client ($1)" >&2; return 1; }
	[ "$reply" = "$fw_token" ] || { echo "unexpected published-port reply ($1): $reply" >&2; return 1; }
	ctl container exec fw-web -- sh -c 'wget -q -T 10 -O /dev/null http://example.com/ && echo EGRESS-OK' |
		grep -q EGRESS-OK || { echo "container egress failed ($1)" >&2; return 1; }
	log "inbound published-port and outbound container traffic work ($1)"
}

# Prints how many seconds until COMMAND succeeds, or fails after LIMIT seconds.
seconds_until() {
	limit=$1
	shift
	start=$(date +%s)
	until "$@" >/dev/null 2>&1; do
		[ $(($(date +%s) - start)) -lt "$limit" ] || { echo "not within $limit s: $*" >&2; return 1; }
		sleep 1
	done
	echo $(($(date +%s) - start))
}

firewalld_running() { [ "$(firewall-cmd --state 2>/dev/null)" = running ]; }
bridge_trusted() { firewall-cmd --zone=trusted --query-interface=velo0; }

test_firewalld() {
	command -v firewall-cmd >/dev/null 2>&1 || package_install firewalld
	service_enable_start firewalld
	seconds_until 60 firewalld_running >/dev/null
	backend=$(sed -n 's/^FirewallBackend=//p' /etc/firewalld/firewalld.conf 2>/dev/null)
	log "firewalld $(firewall-cmd --version), backend ${backend:-default}, default zone $(firewall-cmd --get-default-zone)"
	waited=$(seconds_until 30 bridge_trusted)
	log "velo0 joined the trusted zone ${waited}s after firewalld started"
	start_external_client
	check_container_traffic "firewalld running"

	firewall-cmd --reload >/dev/null
	if bridge_trusted >/dev/null 2>&1; then
		log "velo0 was already back in the trusted zone when the reload returned"
	else
		log "the reload removed velo0 from the trusted zone"
	fi
	waited=$(seconds_until 30 bridge_trusted)
	log "velo0 was back in the trusted zone ${waited}s after firewall-cmd --reload"
	check_container_traffic "after firewall-cmd --reload"

	service_stop firewalld
	check_container_traffic "firewalld stopped"
	service_start firewalld
	seconds_until 60 firewalld_running >/dev/null
	waited=$(seconds_until 30 bridge_trusted)
	log "velo0 was back in the trusted zone ${waited}s after firewalld restarted"
	check_container_traffic "after firewalld restart"
	stop_external_client
	firewall-cmd --get-active-zones > "$results/firewalld-zones.txt"
}

veloos_iptables_rules() {
	[ "$(iptables -w -S FORWARD | grep -c 'VeloOS: allow container networks')" -eq 2 ]
}

test_ufw() {
	command -v ufw >/dev/null 2>&1 || package_install ufw
	ufw allow 22/tcp >/dev/null
	ufw --force enable
	iptables -w -S FORWARD | grep -qx -- '-P FORWARD DROP' ||
		{ iptables -w -S FORWARD; echo "ufw did not set the FORWARD policy to DROP" >&2; return 1; }
	log "$(ufw version | head -n 1), $(iptables --version)"
	waited=$(seconds_until 30 veloos_iptables_rules)
	log "VeloOS's FORWARD ACCEPT rules were present ${waited}s after ufw was enabled"
	start_external_client
	check_container_traffic "ufw enabled"

	ufw reload >/dev/null
	waited=$(seconds_until 30 veloos_iptables_rules)
	log "VeloOS's FORWARD ACCEPT rules were present ${waited}s after ufw reload"
	check_container_traffic "after ufw reload"

	ufw --force disable >/dev/null
	ufw --force enable >/dev/null
	waited=$(seconds_until 30 veloos_iptables_rules)
	log "VeloOS's FORWARD ACCEPT rules were present ${waited}s after ufw was re-enabled"
	check_container_traffic "after ufw disable and enable"
	stop_external_client
	{ ufw status verbose; iptables -w -S FORWARD; } > "$results/ufw.txt"
}

# Coexistence with the distribution's usual host firewall. The firewall stays
# enabled, so a later reboot/verify also covers firewall start at boot.
test_host_firewall() {
	for id in $os_ids; do
		case "$id" in
			rhel | fedora | centos | suse | opensuse*) test_firewalld; return ;;
			debian | ubuntu) test_ufw; return ;;
		esac
	done
	echo "no host firewall is qualified for: $os_ids" >&2
	return 1
}

wl_image=docker.io/library/busybox:1.37
# 1 MiB of random data at a random 64 KiB-aligned offset, fsynced, forever.
wl_writer='trap "exit 0" TERM; n=0; while :; do off=$(od -An -N2 -tu2 /dev/urandom | tr -d " "); dd if=/dev/urandom of=/data/blob bs=64k count=16 seek=$((off % 1008)) conv=notrunc,fsync 2>/dev/null || exit 1; n=$((n + 1)); echo "$n" > /data/writes; done'
wl_quick='trap "exit 0" TERM; while :; do sleep 1; done'

now_ms() { awk '{ printf "%d", $1 * 1000 }' /proc/uptime; }
# The value of FIELD ("Pss", "write_bytes", ...) in a /proc file.
proc_field() { awk -v f="$2:" '$1 == f { print $2; exit }' "$1"; }

# Runs a veloctl command and appends "OP MILLISECONDS EXIT_STATUS" to FILE.
timed() {
	timed_file=$1
	timed_op=$2
	shift 2
	timed_start=$(now_ms)
	if ctl "$@" >/dev/null 2>"$results/timed-stderr.txt"; then timed_rc=0; else timed_rc=$?; fi
	echo "$timed_op $(($(now_ms) - timed_start)) $timed_rc" >> "$timed_file"
	if [ "$timed_rc" -ne 0 ]; then
		{ echo "$(date -u +%FT%TZ) $timed_op failed ($timed_rc): $*"; cat "$results/timed-stderr.txt"; } >> "$results/workload-errors.log"
	fi
	return "$timed_rc"
}

# Count, p50, p95 (nearest rank) and maximum in ms of OP's successful samples in FILE.
latency() {
	awk -v op="$2" '$1 == op && $3 == 0 { print $2 }' "$1" | sort -n | awk '
		{ v[NR] = $1 }
		END {
			if (NR == 0) { print "0 0 0 0"; exit }
			p50 = int(NR * 0.50); if (p50 < NR * 0.50) p50++; if (p50 < 1) p50 = 1
			p95 = int(NR * 0.95); if (p95 < NR * 0.95) p95++; if (p95 < 1) p95 = 1
			printf "%d %d %d %d\n", NR, v[p50], v[p95], v[NR]
		}'
}

# Appends a latency table for OPS in FILE to the report and fails if any
# interactive operation (list, inspect, exec, host, console) has p95 >= 1 s.
latency_report() {
	latency_file=$1
	shift
	latency_ok=0
	{
		echo "| Operation | Samples | Failed | p50 ms | p95 ms | Max ms |"
		echo "|---|---|---|---|---|---|"
	} >> "$report"
	for op in "$@"; do
		read -r samples_n p50 p95 slowest <<-EOF
			$(latency "$latency_file" "$op")
		EOF
		failed=$(awk -v op="$op" '$1 == op && $3 != 0' "$latency_file" | wc -l | tr -d ' ')
		echo "| $op | $samples_n | $failed | $p50 | $p95 | $slowest |" >> "$report"
		case "$op" in
			list | inspect | exec | host | console)
				[ "$samples_n" -gt 0 ] && [ "$p95" -lt 1000 ] ||
					{ echo "$op p95 $p95 ms is not below 1000 ms ($samples_n samples)" >&2; latency_ok=1; } ;;
		esac
	done
	echo >> "$report"
	return "$latency_ok"
}

console_page() { curl -fsS -o /dev/null http://127.0.0.1:8080/; }

# The interactive operations of one round, against container TARGET.
interactive_round() {
	timed "$1" list container list || true
	timed "$1" inspect container inspect "$2" || true
	timed "$1" exec container exec "$2" -- true || true
	timed "$1" host host info || true
	console_start=$(now_ms)
	if console_page; then console_rc=0; else console_rc=$?; fi
	echo "console $(($(now_ms) - console_start)) $console_rc" >> "$1"
}

# The writer may be rewriting /data/writes, so retry until it reads a number.
writer_count() {
	for attempt in 1 2 3 4 5; do
		writes=$(ctl container exec "$1" -- cat /data/writes 2>/dev/null || true)
		case "$writes" in '' | *[!0-9]*) sleep 1 ;; *) echo "$writes"; return ;; esac
	done
	echo 0
}

wait_stopped() {
	attempt=0
	until ctl container inspect "$1" | grep -q '"status": "stopped"'; do
		attempt=$((attempt + 1))
		[ "$attempt" -lt 30 ] || { ctl container inspect "$1"; echo "$1 did not stop" >&2; return 1; }
		sleep 1
	done
}

# A short-lived container on the default network: run, exit, logs, delete.
churn() {
	if timed "$1" churn-run container run wl-churn --image "$wl_image" --network default -- echo churn-ok; then
		wait_stopped wl-churn || echo "churn container did not stop" >> "$results/workload-errors.log"
		ctl container logs wl-churn | grep -qx churn-ok || echo "$(date -u +%FT%TZ) churn container logs lack churn-ok" >> "$results/workload-errors.log"
	fi
	timed "$1" churn-delete container delete wl-churn || true
}

soak_sample() {
	velod_now=$(pgrep -x velod || true)
	[ "$velod_now" = "$velod_pid" ] || echo "$(date -u +%FT%TZ) velod PID changed from $velod_pid to ${velod_now:-none}" >> "$results/workload-errors.log"
	printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$1" \
		"$(proc_field "/proc/$velod_pid/smaps_rollup" Pss)" "$(proc_field "/proc/$velod_pid/smaps_rollup" Rss)" \
		"$(ls "/proc/$velod_pid/fd" | wc -l | tr -d ' ')" "$(proc_field "/proc/$velod_pid/status" Threads)" \
		"$(proc_field "/proc/$containerd_pid/smaps_rollup" Pss)" "$(veloos_shim_count)" \
		"$(proc_field /proc/meminfo MemAvailable)" >> "$samples"
}

veloos_shim_count() {
	shims=0
	for pid in $(pgrep -f containerd-shim-runc-v2 || true); do
		tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | grep -q -- '-namespace veloos ' && shims=$((shims + 1))
	done
	echo "$shims"
}

# Median of COLUMN in the soak samples with FROM <= elapsed seconds <= TO.
sample_median() {
	awk -F'\t' -v column="$1" -v from="$2" -v to="$3" 'NR > 1 && $1 >= from && $1 <= to { print $column }' "$samples" |
		sort -n | awk '{ v[NR] = $1 } END { if (NR) print v[int((NR + 1) / 2)]; else print 0 }'
}
sample_max() {
	awk -F'\t' -v column="$1" 'NR > 1 && $column > max { max = $column } END { print max + 0 }' "$samples"
}

# README "Workload qualification": WORKLOAD_CONTAINERS containers on the default
# network, WORKLOAD_WRITERS of them writing random fsynced blocks to their own
# managed volume. Measures velod's writes without API activity, interactive
# latency under the write load, then soaks for SOAK_SECONDS with periodic
# reads, exec, restarts and container churn.
test_workload() {
	wl_count=${WORKLOAD_CONTAINERS:-50}
	wl_writers=${WORKLOAD_WRITERS:-3}
	wl_soak=${SOAK_SECONDS:-7200}
	wl_idle=${IDLE_WRITE_SECONDS:-600}
	wl_rounds=${LATENCY_ROUNDS:-100}
	report=$results/workload.md
	load_ops=$results/workload-latency.txt
	soak_ops=$results/soak-latency.txt
	samples=$results/soak-samples.tsv
	: > "$load_ops"
	: > "$soak_ops"
	: > "$results/workload-errors.log"
	velod_pid=$(pgrep -x velod)
	containerd_pid=$(pgrep -x containerd | head -n 1)
	restart_target=$(printf 'wl-%02d' "$wl_count")
	echo "# VeloOS workload qualification" > "$report"
	{
		echo
		echo "$(velod version), $(containerd --version | awk '{ print $1, $3 }'), $(nproc) vCPU," \
			"$(($(proc_field /proc/meminfo MemTotal) / 1024)) MiB RAM, $(. /etc/os-release && echo "$PRETTY_NAME"), $(date -u +%FT%TZ)"
		echo
		echo "$wl_count containers on the default network: $wl_writers write 1 MiB of random data at" \
			"random offsets with fsync to their own 128 MiB managed volume, continuously (CPU limit 0.5 each);" \
			"$restart_target traps SIGTERM and is restarted during the soak; the rest run sleep."
		echo
	} >> "$report"

	log "starting $wl_count containers ($wl_writers volume writers) on the default network"
	ctl image pull "$wl_image" >/dev/null
	i=1
	while [ "$i" -le "$wl_count" ]; do
		name=$(printf 'wl-%02d' "$i")
		if [ "$i" -le "$wl_writers" ]; then
			ctl volume create "$name" --size-mib 128 >/dev/null
			timed "$load_ops" run container run "$name" --image "$wl_image" --network default --restart always \
				--cpus 0.5 --mount "$(volume_mount_arg "$name")" -- sh -c "$wl_writer"
		elif [ "$name" = "$restart_target" ]; then
			timed "$load_ops" run container run "$name" --image "$wl_image" --network default --restart always -- sh -c "$wl_quick"
		else
			timed "$load_ops" run container run "$name" --image "$wl_image" --network default --restart always -- sleep 86400
		fi
		i=$((i + 1))
	done
	i=1
	while [ "$i" -le "$wl_count" ]; do
		wait_running "$(printf 'wl-%02d' "$i")"
		i=$((i + 1))
	done
	running=$(ctl --output json container list | tr -d ' \n' | grep -o '"status":"running"' | wc -l | tr -d ' ')
	shims=$(veloos_shim_count)
	host_used=$(($(proc_field /proc/meminfo MemTotal) - $(proc_field /proc/meminfo MemAvailable)))
	echo "- Running containers (including matrix-keepalive): $running; VeloOS shims: $shims" >> "$report"
	echo "- Host used memory with the workload: $((host_used / 1024)) MiB" >> "$report"
	[ "$running" -ge $((wl_count + 1)) ] || { ctl container list; echo "only $running containers are running" >&2; return 1; }

	# write_bytes counts data the process sent towards storage (page cache
	# included); syscw also counts socket writes, such as velod's gRPC calls
	# to containerd from its 3 s supervisor pass.
	log "measuring control-plane writes for ${wl_idle}s without API activity"
	write_bytes_before=$(proc_field "/proc/$velod_pid/io" write_bytes)
	syscw_before=$(proc_field "/proc/$velod_pid/io" syscw)
	containerd_bytes_before=$(proc_field "/proc/$containerd_pid/io" write_bytes)
	sleep "$wl_idle"
	write_bytes=$(($(proc_field "/proc/$velod_pid/io" write_bytes) - write_bytes_before))
	syscw=$(($(proc_field "/proc/$velod_pid/io" syscw) - syscw_before))
	containerd_bytes=$(($(proc_field "/proc/$containerd_pid/io" write_bytes) - containerd_bytes_before))
	echo "- velod writes in ${wl_idle}s without API activity: $write_bytes bytes to storage;" \
		"$syscw write system calls, including socket IPC with containerd" >> "$report"
	echo "- containerd writes in the same ${wl_idle}s: $containerd_bytes bytes to storage" >> "$report"
	echo >> "$report"

	log "measuring interactive latency under the volume write load ($wl_rounds rounds)"
	writes_before=$(writer_count wl-01)
	i=1
	while [ "$i" -le "$wl_rounds" ]; do
		interactive_round "$load_ops" "$(printf 'wl-%02d' $((i % wl_count + 1)))"
		i=$((i + 1))
	done
	writes_after=$(writer_count wl-01)
	{
		echo "## Interactive latency under sustained volume writes"
		echo
		echo "$wl_rounds sequential rounds; wl-01 completed $((writes_after - writes_before)) fsynced 1 MiB writes meanwhile."
		echo
	} >> "$report"
	status=0
	latency_report "$load_ops" list inspect exec host console run || status=1
	[ "$writes_after" -gt "$writes_before" ] || { echo "wl-01 made no volume writes during the latency test" >&2; status=1; }

	log "soaking for ${wl_soak}s"
	printf 'elapsed_s\tvelod_pss_kib\tvelod_rss_kib\tvelod_fds\tvelod_threads\tcontainerd_pss_kib\tveloos_shims\tmem_available_kib\n' > "$samples"
	soak_writes_before=""
	for writer in $(i=1; while [ "$i" -le "$wl_writers" ]; do printf 'wl-%02d ' "$i"; i=$((i + 1)); done); do
		soak_writes_before="$soak_writes_before $(writer_count "$writer")"
	done
	soak_start=$(now_ms)
	next_sample=0
	round=0
	while :; do
		elapsed=$((($(now_ms) - soak_start) / 1000))
		[ "$elapsed" -lt "$wl_soak" ] || break
		if [ "$elapsed" -ge "$next_sample" ]; then
			soak_sample "$elapsed"
			next_sample=$((next_sample + 60))
		fi
		round=$((round + 1))
		interactive_round "$soak_ops" "$(printf 'wl-%02d' $((round % wl_count + 1)))"
		[ $((round % 6)) -ne 0 ] || churn "$soak_ops"
		[ $((round % 30)) -ne 0 ] || timed "$soak_ops" restart container restart "$restart_target" || true
		sleep 5
	done
	soak_sample "$wl_soak"
	{
		echo "## ${wl_soak}s soak"
		echo
		echo "$round rounds of list, inspect, exec, host info and console page, 5 s apart; a short-lived" \
			"container ran and was deleted every 6 rounds and $restart_target was restarted every 30 rounds."
		echo
	} >> "$report"
	latency_report "$soak_ops" list inspect exec host console churn-run churn-delete restart || status=1
	failures=$(awk '$3 != 0' "$load_ops" "$soak_ops" | wc -l | tr -d ' ')
	[ "$failures" -eq 0 ] || { echo "$failures operations failed; see workload-errors.log" >&2; status=1; }
	if [ -s "$results/workload-errors.log" ]; then
		cat "$results/workload-errors.log" >&2
		status=1
	fi
	index=0
	for writer in $(i=1; while [ "$i" -le "$wl_writers" ]; do printf 'wl-%02d ' "$i"; i=$((i + 1)); done); do
		index=$((index + 1))
		before=$(echo $soak_writes_before | cut -d' ' -f"$index")
		after=$(writer_count "$writer")
		echo "- $writer: $((after - before)) fsynced 1 MiB writes during the soak" >> "$report"
		[ "$after" -gt "$before" ] || { echo "$writer stopped writing during the soak" >&2; status=1; }
	done
	restarts=$(ctl --output json container list | tr -d ' \n' | grep -o '"restarts":[0-9]*' | cut -d: -f2 | awk '{ s += $1 } END { print s + 0 }')
	echo "- Automatic container restarts: $restarts" >> "$report"
	[ "$restarts" -eq 0 ] || { ctl container list; echo "containers restarted automatically during the workload" >&2; status=1; }

	# Memory and descriptor growth: the median of the last sixth of the soak
	# against the median between 1/12 and 3/12 (10-30 minutes of a 2-hour soak).
	early_from=$((wl_soak / 12))
	early_to=$((wl_soak / 4))
	late_from=$((wl_soak - wl_soak / 6))
	early_pss=$(sample_median 2 "$early_from" "$early_to")
	late_pss=$(sample_median 2 "$late_from" "$wl_soak")
	early_fds=$(sample_median 4 "$early_from" "$early_to")
	late_fds=$(sample_median 4 "$late_from" "$wl_soak")
	{
		echo "- velod PSS median: $((early_pss / 1024)) MiB at ${early_from}-${early_to}s, $((late_pss / 1024)) MiB at ${late_from}-${wl_soak}s; maximum $(($(sample_max 2) / 1024)) MiB"
		echo "- velod open files median: $early_fds then $late_fds; maximum $(sample_max 4)"
		echo "- containerd PSS maximum: $(($(sample_max 6) / 1024)) MiB"
		echo "- Lowest MemAvailable: $(($(awk -F'\t' 'NR > 1 && (min == "" || $8 < min) { min = $8 } END { print min + 0 }' "$samples") / 1024)) MiB"
		echo "- velod PID unchanged: $([ "$(pgrep -x velod || true)" = "$velod_pid" ] && echo yes || echo no)"
	} >> "$report"
	[ "$late_pss" -lt $((early_pss + 8192)) ] ||
		{ echo "velod PSS grew from $early_pss KiB to $late_pss KiB during the soak" >&2; status=1; }
	[ "$late_fds" -le $((early_fds + 5)) ] ||
		{ echo "velod open files grew from $early_fds to $late_fds during the soak" >&2; status=1; }

	log "removing the workload"
	i=1
	while [ "$i" -le "$wl_count" ]; do
		name=$(printf 'wl-%02d' "$i")
		ctl container kill "$name" >/dev/null 2>&1 || true
		ctl container delete "$name" >/dev/null
		[ "$i" -gt "$wl_writers" ] || ctl volume delete "$name" >/dev/null
		i=$((i + 1))
	done
	wait_running matrix-keepalive
	check_no_leaks workload || status=1
	cat "$report"
	return "$status"
}

install_prerequisites() {
	missing=
	for tool in mkfs.ext4 e2fsck resize2fs mount umount pgrep tar gzip curl nft; do
		command -v "$tool" >/dev/null 2>&1 || missing="$missing $tool"
	done
	[ -z "$missing" ] && return
	log "installing prerequisites for:$missing"
	case " $os_ids " in
		*" alpine "*) package_install e2fsprogs e2fsprogs-extra util-linux-misc procps tar gzip curl nftables ;;
		*) package_install e2fsprogs util-linux procps tar gzip curl nftables ;;
	esac
}

install_container_selinux_policy() {
	[ -r /sys/fs/selinux/enforce ] || return 0
	case " $os_ids " in
		*" rhel "* | *" fedora "* | *" suse "* | *" opensuse"*)
			command -v rpm >/dev/null 2>&1 || return
			rpm -q container-selinux >/dev/null 2>&1 || {
				log "installing container-selinux policy"
				package_install container-selinux
			}
			;;
	esac
}

# openSUSE minimal images ship kernel-default-base, which omits ipvlan; the
# full kernel-default package provides it for the same running kernel.
install_full_kernel_modules() {
	case " $os_ids " in
		*" suse "* | *" opensuse"*) ;;
		*) return ;;
	esac
	rpm -q kernel-default-base >/dev/null 2>&1 || return 0
	log "replacing kernel-default-base with kernel-default (ipvlan)"
	zypper --non-interactive install --force-resolution --no-recommends kernel-default
	modprobe ipvlan || {
		echo "kernel-default has no ipvlan module for the running kernel $(uname -r); refresh the image with REFRESH=1" >&2
		return 1
	}
}

install_containerd() {
	tar -xzf containerd.tar.gz -C /usr/local
	mkdir -p /usr/local/sbin
	install -m 0755 runc /usr/local/sbin/runc
	if [ "$init" = systemd ]; then
		cat > /etc/systemd/system/containerd.service <<-'EOF'
			[Unit]
			Description=containerd container runtime
			After=network.target local-fs.target

			[Service]
			ExecStartPre=-/sbin/modprobe overlay
			ExecStart=/usr/local/bin/containerd
			Type=notify
			Delegate=yes
			KillMode=process
			Restart=always
			RestartSec=5
			LimitNOFILE=infinity
			TasksMax=infinity
			OOMScoreAdjust=-999

			[Install]
			WantedBy=multi-user.target
		EOF
	else
		cat > /etc/init.d/containerd <<-'EOF'
			#!/sbin/openrc-run
			description="containerd container runtime"
			command="/usr/local/bin/containerd"
			command_background="yes"
			pidfile="/run/${RC_SVCNAME}.pid"
			output_log="/var/log/containerd.log"
			error_log="/var/log/containerd.log"

			depend() {
				need net localmount
				after firewall
			}
		EOF
		chmod 0755 /etc/init.d/containerd
		# Same-second dependency caches can miss a new script; see install.sh.
		rc-update -u
		rc-update add cgroups boot
		rc-service cgroups start
	fi
	service_enable_start containerd
}

install_veloos() {
	install_package artifacts
	for path in /usr/bin/velod /usr/bin/veloctl; do
		[ -x "$path" ] || { echo "$path was not installed" >&2; exit 1; }
	done
	[ "$(stat -c %a /var/lib/veloos)" = 700 ] || { echo "/var/lib/veloos is not mode 0700" >&2; exit 1; }
	if [ "$init" = systemd ]; then
		[ -f /usr/lib/systemd/system/velod.service ] || { echo "velod.service missing" >&2; exit 1; }
	else
		[ -x /etc/init.d/velod ] || { echo "OpenRC velod service missing" >&2; exit 1; }
	fi
}

case "$phase" in
	install)
		{
			uname -a
			cat /etc/os-release
		} > "$results/system.txt"
		install_prerequisites
		install_container_selinux_policy
		install_full_kernel_modules
		install_containerd
		# selinux-audit reports AVC records from here on, across reboots.
		LC_ALL=C date '+%x %T' > "$installed_at_file"
		install_veloos
		expected="velod $(cat expected-version)"
		[ "$(velod version)" = "$expected" ] || { echo "installed $(velod version), expected $expected" >&2; exit 1; }
		veloctl version
		containerd --version
		runc --version | head -n 1
		;;
	check)
		velod check
		;;
	live)
		export VELOOS_TEST_CONTAINERD_SOCKET=/run/containerd/containerd.sock
		export VELOOS_TEST_FIREWALL=1 VELOOS_TEST_DNS=1 VELOOS_TEST_STORAGE=1
		export VELOOS_TEST_CLI_BINARY=/usr/bin/veloctl
		status=0
		./runtime.test -test.v -test.timeout 30m -test.run '^TestLive' || status=1
		./api.test -test.v -test.timeout 40m -test.run '^Test(Live|CLIExecutable)' || status=1
		exit "$status"
		;;
	service)
		umask 077
		head -c 24 /dev/urandom | base64 | tr -d '\n' > "$password_file"
		velod init -data-dir /var/lib/veloos -password-file "$password_file"
		service_enable_start velod
		wait_for_api
		ctl host info
		ctl image pull docker.io/library/busybox:1.37
		ctl container run matrix-keepalive --image docker.io/library/busybox:1.37 \
			--network default --restart always -- sleep 86400
		ctl container list
		COUNTS=${COUNTS:-"0 10"} SETTLE=10 SAMPLE=20 VELOOS_PASSWORD_FILE="$password_file" \
			OUTPUT="$results/footprint.md" sh ./footprint.sh
		recover_after_daemon_crash
		;;
	footprint-long)
		ctl container stop matrix-keepalive
		ctl container delete matrix-keepalive
		report=$results/footprint-10min.md
		COUNTS="0 10" SETTLE=600 SAMPLE=30 VELOOS_PASSWORD_FILE="$password_file" \
			OUTPUT="$report" sh ./footprint.sh
		row() { awk -F'|' -v count="$1" -v column="$2" '$2 ~ "^[[:space:]]*" count "[[:space:]]*$" { gsub(/[[:space:]]/, "", $column); print $column }' "$report"; }
		idle_velod=$(row 0 4)
		idle_containerd=$(row 0 7)
		loaded_velod=$(row 10 4)
		host_used=$(awk -F': ' '/^- Host used memory/ { split($2, fields, " "); print fields[1] }' "$report")
		[ -n "$idle_velod" ] && [ -n "$idle_containerd" ] && [ -n "$loaded_velod" ] ||
			{ echo "footprint report is missing acceptance measurements" >&2; exit 1; }
		idle_stack=$(awk -v a="$idle_velod" -v b="$idle_containerd" 'BEGIN { printf "%.1f", a + b }')
		echo "footprint gate: containerd + velod PSS with no workloads ${idle_stack} MiB (limit <90);" \
			"velod PSS with 10 containers ${loaded_velod} MiB (limit <40);" \
			"host used memory ${host_used:-unknown} MiB (informational)" | tee -a "$report"
		awk -v used="$idle_stack" 'BEGIN { exit !(used < 90) }' ||
			{ echo "containerd + velod idle PSS exceeded 90 MiB: $idle_stack MiB" >&2; exit 1; }
		awk -v pss="$loaded_velod" 'BEGIN { exit !(pss < 40) }' ||
			{ echo "velod PSS with 10 containers exceeded 40 MiB: $loaded_velod MiB" >&2; exit 1; }
		;;
	selinux-audit)
		capture_selinux_audit
		;;
	backup-restore)
		test_backup_restore
		;;
	powercut-prep)
		prepare_powercut
		;;
	powercut-verify)
		verify_after_powercut
		;;
	interrupted-ops)
		test_interrupted_operations
		;;
	upgrade)
		test_upgrade
		;;
	rollback)
		test_rollback
		;;
	host-firewall)
		test_host_firewall
		;;
	workload)
		test_workload
		;;
	verify)
		for service in containerd velod; do
			service_active "$service" || { echo "$service is not running after reboot" >&2; exit 1; }
		done
		wait_for_api
		attempt=0
		until ctl --output json container list | tr -d ' \n' | grep -q '"id":"matrix-keepalive"[^}]*"status":"running"'; do
			attempt=$((attempt + 1))
			[ "$attempt" -lt 30 ] || { ctl container list; echo "matrix-keepalive did not restart" >&2; exit 1; }
			sleep 2
		done
		ctl container list
		if command -v firewall-cmd >/dev/null 2>&1 && firewalld_running; then
			waited=$(seconds_until 30 bridge_trusted)
			log "velo0 was in firewalld's trusted zone within ${waited}s"
		fi
		if command -v ufw >/dev/null 2>&1 && ufw status | grep -q '^Status: active'; then
			waited=$(seconds_until 30 veloos_iptables_rules)
			log "VeloOS's FORWARD ACCEPT rules were present within ${waited}s"
		fi
		;;
	*)
		echo "unknown phase $phase" >&2
		exit 2
		;;
esac
log "ok"
