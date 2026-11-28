#!/bin/sh
# Measures the memory, CPU and disk footprint of a running velod with 0..N
# idle containers and writes a Markdown report.
#
# Run as root against an initialized, running velod:
#   sudo VELOOS_PASSWORD_FILE=/root/veloos-admin.pw ./test/footprint.sh
#
# Containers use network "none" by default so host networking is unchanged.
# Set NETWORK=default to include bridge/NAT setup in the measurement.
set -eu

COUNTS=${COUNTS:-"0 10 25"}
IMAGE=${IMAGE:-docker.io/library/busybox:1.37}
NETWORK=${NETWORK:-none}
SETTLE=${SETTLE:-20}
SAMPLE=${SAMPLE:-30}
DATA_DIR=${VELOD_DATA_DIR:-/var/lib/veloos}
SERVER=${VELOOS_SERVER:-http://127.0.0.1:8080}
USERNAME=${VELOOS_USERNAME:-admin}
OUTPUT=${OUTPUT:-footprint-$(hostname)-$(date +%Y%m%d-%H%M%S).md}
PREFIX=fp-test

fail() { echo "footprint: $*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || fail "run as root (it reads /proc of root-owned daemons)"
[ -n "${VELOOS_PASSWORD_FILE:-}" ] && [ -r "$VELOOS_PASSWORD_FILE" ] ||
	fail "set VELOOS_PASSWORD_FILE to an owner-only file containing the admin password"
for count in $COUNTS; do
	case "$count" in '' | *[!0-9]*) fail "COUNTS must be non-negative integers" ;; esac
done
VELOCTL=${VELOCTL:-$(command -v veloctl || true)}
[ -n "$VELOCTL" ] && [ -x "$VELOCTL" ] || fail "veloctl not found; set VELOCTL"
VELOD_BIN=${VELOD_BIN:-$(command -v velod || true)}

VELOD_PID=${VELOD_PID:-$(pgrep -x velod || true)}
[ -n "$VELOD_PID" ] || fail "velod is not running"
[ "$(echo "$VELOD_PID" | wc -w)" -eq 1 ] || fail "several velod processes; set VELOD_PID"
CONTAINERD_PID=$(pgrep -x containerd | head -n 1 || true)
[ -n "$CONTAINERD_PID" ] || fail "containerd is not running"

work=$(mktemp -d /tmp/veloos-footprint.XXXXXX)
SESSION="$work/session.json"
created=""
ctl() { "$VELOCTL" --server "$SERVER" --session-file "$SESSION" "$@"; }
cleanup() {
	for name in $created; do
		ctl container stop "$name" >/dev/null 2>&1 || true
		ctl container delete "$name" >/dev/null 2>&1 || true
	done
	[ -f "$SESSION" ] && ctl logout >/dev/null 2>&1 || true
	case "$work" in /tmp/veloos-footprint.*) rm -rf -- "$work" ;; esac
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# kB value of a field from /proc/PID/smaps_rollup, /proc/PID/status or /proc/meminfo.
kb() { awk -v f="$2:" '$1 == f { print $2; found = 1; exit } END { if (!found) print 0 }' "$1" 2>/dev/null || echo 0; }
# utime + stime in clock ticks; the command name may contain spaces.
ticks() { sed 's/^.*) //' "/proc/$1/stat" | awk '{ print $12 + $13 }'; }
mib() { awk -v k="$1" 'BEGIN { printf "%.1f", k / 1024 }'; }

# runc shims started for VeloOS's containerd namespace only.
veloos_shims() {
	for pid in $(pgrep -f containerd-shim-runc-v2 || true); do
		if tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | grep -q -- '-namespace veloos '; then
			echo "$pid"
		fi
	done
}

sum_pss() {
	total=0
	for pid in "$@"; do
		value=$(kb "/proc/$pid/smaps_rollup" Pss)
		total=$((total + value))
	done
	echo "$total"
}

host_used_kb() {
	total=$(kb /proc/meminfo MemTotal)
	available=$(kb /proc/meminfo MemAvailable)
	echo $((total - available))
}

hz=$(getconf CLK_TCK)
rows=""
host_used_before_login=$(host_used_kb)
measure() {
	count=$1
	sleep "$SETTLE"
	start=$(ticks "$VELOD_PID")
	sleep "$SAMPLE"
	end=$(ticks "$VELOD_PID")
	cpu=$(awk -v d=$((end - start)) -v hz="$hz" -v s="$SAMPLE" 'BEGIN { printf "%.2f", 100 * d / hz / s }')
	rss=$(kb "/proc/$VELOD_PID/smaps_rollup" Rss)
	pss=$(kb "/proc/$VELOD_PID/smaps_rollup" Pss)
	hwm=$(kb "/proc/$VELOD_PID/status" VmHWM)
	containerd_pss=$(sum_pss "$CONTAINERD_PID")
	shims=$(veloos_shims)
	# shellcheck disable=SC2086
	shim_pss=$(sum_pss $shims)
	shim_count=$(echo "$shims" | grep -c . || true)
	per_shim=0
	[ "$shim_count" -gt 0 ] && per_shim=$((shim_pss / shim_count))
	rows="$rows| $count | $(mib "$rss") | $(mib "$pss") | $(mib "$hwm") | $cpu | $(mib "$containerd_pss") | $shim_count | $(mib "$shim_pss") | $(mib "$per_shim") |
"
	echo "footprint: $count containers: velod PSS $(mib "$pss") MiB, CPU $cpu%" >&2
}

rss_before_login=$(kb "/proc/$VELOD_PID/smaps_rollup" Rss)
pss_before_login=$(kb "/proc/$VELOD_PID/smaps_rollup" Pss)
ctl login --username "$USERNAME" --password-stdin < "$VELOOS_PASSWORD_FILE" >/dev/null
rss_after_login=$(kb "/proc/$VELOD_PID/smaps_rollup" Rss)
pss_after_login=$(kb "/proc/$VELOD_PID/smaps_rollup" Pss)
hwm_before_pull=$(kb "/proc/$VELOD_PID/status" VmHWM)
ctl image pull "$IMAGE" >/dev/null
hwm_after_pull=$(kb "/proc/$VELOD_PID/status" VmHWM)

running=0
for target in $COUNTS; do
	while [ "$running" -lt "$target" ]; do
		running=$((running + 1))
		name="$PREFIX-$running"
		created="$created $name"
		ctl container run "$name" --image "$IMAGE" --network "$NETWORK" \
			--memory-mib 16 --pids-limit 16 -- sleep 86400 >/dev/null
	done
	measure "$target"
done

size_of() { if [ -n "$1" ] && [ -f "$1" ]; then mib $(($(stat -c %s "$1") / 1024)); else echo n/a; fi; }
du_mib() { if [ -d "$1" ]; then mib "$(du -sk "$1" | awk '{ print $1 }')"; else echo n/a; fi; }
os=$( (. /etc/os-release && echo "${PRETTY_NAME:-unknown}") 2>/dev/null || echo unknown)
containerd_version=$(containerd --version 2>/dev/null | awk '{ print $3 }')

{
	echo "# VeloOS footprint report"
	echo
	echo "- Host: $os, kernel $(uname -r), $(uname -m), $(nproc) CPUs, $(mib "$(kb /proc/meminfo MemTotal)") MiB RAM"
	echo "- containerd ${containerd_version:-unknown}; image \`$IMAGE\`; network \`$NETWORK\`"
	echo "- Each row: settle ${SETTLE}s, then velod CPU averaged over ${SAMPLE}s; memory in MiB"
	echo "- Test counts are additional to existing workloads; daemon and shim memory includes those workloads"
	echo "- Host used memory before this script's login: $(mib "$host_used_before_login") MiB (MemTotal - MemAvailable)"
	echo "- velod RSS/PSS before this script's login: $(mib "$rss_before_login") / $(mib "$pss_before_login") MiB"
	echo "- velod RSS/PSS immediately after login: $(mib "$rss_after_login") / $(mib "$pss_after_login") MiB"
	echo "- velod peak RSS before/after image pull: $(mib "$hwm_before_pull") / $(mib "$hwm_after_pull") MiB"
	echo "- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory"
	echo
	echo "| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |"
	echo "|---:|---:|---:|---:|---:|---:|---:|---:|---:|"
	printf '%s' "$rows"
	echo
	echo "| Disk | MiB |"
	echo "|---|---:|"
	echo "| velod binary | $(size_of "$VELOD_BIN") |"
	echo "| veloctl binary | $(size_of "$VELOCTL") |"
	echo "| Data directory ($DATA_DIR) | $(du_mib "$DATA_DIR") |"
	echo
	echo "PSS divides shared pages between processes, so it is the fair per-process"
	echo "number. containerd starts one shim per running container; shims are"
	echo "reported separately from velod."
} > "$OUTPUT"

echo "footprint: report written to $OUTPUT" >&2
cat "$OUTPUT"
