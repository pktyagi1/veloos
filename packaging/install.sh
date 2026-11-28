#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "Run this installer as root (for example: sudo ./install.sh)." >&2
	exit 1
fi

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
for binary in velod veloctl; do
	if [ ! -x "$script_dir/bin/$binary" ]; then
		echo "Release bundle is missing executable bin/$binary." >&2
		exit 1
	fi
done
if ! "$script_dir/bin/velod" version >/dev/null 2>&1; then
	echo "This bundle's binaries do not run on this host ($(uname -m)); VeloOS 1.x releases support x86_64 only." >&2
	exit 1
fi

install -d -o root -g root -m 0755 /usr/bin
install -o root -g root -m 0755 "$script_dir/bin/velod" /usr/bin/velod
install -o root -g root -m 0755 "$script_dir/bin/veloctl" /usr/bin/veloctl
# An existing admin account means this is an upgrade or reinstall: the data
# directory is kept as is and only needs the service (re)started.
existing=0
[ -f /var/lib/veloos/admin.json ] && existing=1
install -d -o root -g root -m 0700 /var/lib/veloos

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
	install -d -o root -g root -m 0755 /usr/lib/systemd/system
	install -o root -g root -m 0644 "$script_dir/packaging/systemd/velod.service" /usr/lib/systemd/system/velod.service
	systemctl daemon-reload
	if [ "$existing" = 1 ]; then
		echo "Installed $(/usr/bin/velod version); existing data in /var/lib/veloos was kept. Start or restart the service:"
		echo "  systemctl restart velod"
	else
		echo "Installed the systemd unit. Initialize the admin account, then enable the service:"
		echo "  /usr/bin/velod init -data-dir /var/lib/veloos"
		echo "  systemctl enable --now velod"
	fi
elif command -v openrc-run >/dev/null 2>&1 || [ -x /sbin/openrc-run ]; then
	install -d -o root -g root -m 0755 /etc/init.d
	install -o root -g root -m 0755 "$script_dir/packaging/openrc/velod" /etc/init.d/velod
	# OpenRC only notices new scripts newer than its dependency cache, compared
	# in whole seconds. Without a forced update, a cache built in the same second
	# omits velod, so it is neither stopped at shutdown nor started at boot.
	rc-update -u
	if [ "$existing" = 1 ]; then
		echo "Installed $(/usr/bin/velod version); existing data in /var/lib/veloos was kept. Start or restart the service:"
		echo "  rc-service velod restart"
	else
		echo "Installed the OpenRC service. Initialize the admin account, then enable and start it:"
		echo "  /usr/bin/velod init -data-dir /var/lib/veloos"
		echo "  rc-update add velod default"
		echo "  rc-service velod start"
	fi
else
	echo "Installed the binaries. No supported init system was detected."
	echo "Initialize the admin account, then run /usr/bin/velod --data-dir=/var/lib/veloos."
fi

echo "Before starting workloads, verify host prerequisites with: /usr/bin/velod check"
