#!/bin/sh
set -eu

usage() {
	echo "Usage: $0 VERSION OUTPUT_DIR [--skip-rpm]" >&2
	exit 2
}

[ "$#" -ge 2 ] && [ "$#" -le 3 ] || usage
version=$1
output_dir=$2
skip_rpm=${3:-}
case "$version" in
	''|*[!0-9A-Za-z.+~]*|[!0-9]*) echo "VERSION must begin with a digit and contain only digits, letters, '.', '+' or '~'." >&2; exit 2 ;;
esac
if [ -n "$skip_rpm" ] && [ "$skip_rpm" != "--skip-rpm" ]; then
	usage
fi

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
goarch=${GOARCH:-$(go env GOARCH)}
case "$goarch" in
	amd64) deb_arch=amd64; rpm_arch=x86_64 ;;
	*) echo "VeloOS 1.x release packages are qualified for x86_64 (GOARCH=amd64) only, not $goarch." >&2; exit 2 ;;
esac
# RPMs must be built with the target family's macros (unit and state paths).
# RPM-family hosts build natively; other hosts build inside an EL container.
host_family=other
if [ -r /etc/os-release ]; then
	for id in $(. /etc/os-release && echo "${ID:-} ${ID_LIKE:-}"); do
		case "$id" in
			rhel|centos|fedora|rocky|almalinux|ol|suse|opensuse*|sles) host_family=rpm; break ;;
		esac
	done
fi
rpm_mode=
container_tool=
if [ -z "$skip_rpm" ]; then
	if [ "$host_family" = rpm ]; then
		if ! command -v rpmbuild >/dev/null 2>&1; then
			echo "rpmbuild is required on this RPM-based host: install rpm-build and systemd-rpm-macros, or pass --skip-rpm." >&2
			exit 1
		fi
		rpm_mode=native
	else
		for tool in podman docker; do
			if command -v "$tool" >/dev/null 2>&1; then container_tool=$tool; break; fi
		done
		if [ -z "$container_tool" ]; then
			echo "This host is not RPM-based: building the RPM needs podman or docker (for an EL build container), or pass --skip-rpm." >&2
			exit 1
		fi
		rpm_mode=container
	fi
fi
if ! command -v dpkg-deb >/dev/null 2>&1; then
	echo "dpkg-deb is required to produce the Debian package." >&2
	exit 1
fi

mkdir -p "$output_dir"
output_dir=$(CDPATH= cd -- "$output_dir" && pwd)
work=$(mktemp -d /tmp/veloos-package.XXXXXX)
cleanup() {
	case "$work" in
		/tmp/veloos-package.*) rm -rf -- "$work" ;;
		*) echo "Refusing to remove unexpected temporary path: $work" >&2; return 1 ;;
	esac
}
trap cleanup EXIT
bundle="$work/veloos-$version-linux-$goarch"
mkdir -p "$bundle/bin" "$bundle/packaging/systemd" "$bundle/packaging/openrc"

(
	cd "$root"
	ldflags="-s -w -X github.com/pktyagi1/veloos/internal/version.Version=$version"
	GOOS=linux GOARCH="$goarch" CGO_ENABLED=0 go build -trimpath -ldflags="$ldflags" -o "$bundle/bin/velod" ./cmd/velod
	GOOS=linux GOARCH="$goarch" CGO_ENABLED=0 go build -trimpath -ldflags="$ldflags" -o "$bundle/bin/veloctl" ./cmd/veloctl
	[ "$("$bundle/bin/velod" version)" = "velod $version" ] || { echo "velod does not report version $version" >&2; exit 1; }
)
install -m 0644 "$root/packaging/systemd/velod.service" "$bundle/packaging/systemd/velod.service"
install -m 0644 "$root/packaging/openrc/velod" "$bundle/packaging/openrc/velod"
install -m 0755 "$root/packaging/install.sh" "$bundle/install.sh"
install -m 0644 "$root/LICENSE" "$root/NOTICE" "$bundle/"
GOARCH="$goarch" "$root/packaging/third-party-notices.sh" "$bundle/THIRD_PARTY_NOTICES"
chmod 0644 "$bundle/THIRD_PARTY_NOTICES"
legal_files="LICENSE NOTICE THIRD_PARTY_NOTICES"

tar -C "$work" -czf "$output_dir/veloos-$version-linux-$goarch.tar.gz" "veloos-$version-linux-$goarch"

deb_root="$work/deb"
mkdir -p "$deb_root/DEBIAN" "$deb_root/usr/bin" "$deb_root/usr/lib/systemd/system" "$deb_root/var/lib/veloos" \
	"$deb_root/usr/share/doc/veloos"
install -m 0755 "$bundle/bin/velod" "$deb_root/usr/bin/velod"
install -m 0755 "$bundle/bin/veloctl" "$deb_root/usr/bin/veloctl"
install -m 0644 "$root/packaging/systemd/velod.service" "$deb_root/usr/lib/systemd/system/velod.service"
for file in $legal_files; do
	install -m 0644 "$bundle/$file" "$deb_root/usr/share/doc/veloos/$file"
done
# Minimized Debian/Ubuntu images drop /usr/share/doc/* except */copyright, so
# copyright repeats all three files.
{
	cat "$bundle/NOTICE"
	printf '\n================================================================\n\n'
	cat "$bundle/LICENSE"
	printf '\n'
	cat "$bundle/THIRD_PARTY_NOTICES"
} > "$deb_root/usr/share/doc/veloos/copyright"
chmod 0644 "$deb_root/usr/share/doc/veloos/copyright"
install -m 0700 -d "$deb_root/var/lib/veloos"
chmod 0755 "$deb_root/DEBIAN" "$deb_root/usr" "$deb_root/usr/bin" \
	"$deb_root/usr/lib" "$deb_root/usr/lib/systemd" "$deb_root/usr/lib/systemd/system" \
	"$deb_root/usr/share" "$deb_root/usr/share/doc" "$deb_root/usr/share/doc/veloos" \
	"$deb_root/var" "$deb_root/var/lib"
cat > "$deb_root/DEBIAN/control" <<EOF
Package: veloos
Version: $version
Section: admin
Priority: optional
Architecture: $deb_arch
Maintainer: VeloOS maintainers
Description: Single-host container management
 VeloOS is a single-host container management service using containerd.
EOF
for maintainer_script in postinst prerm postrm; do
	install -m 0755 "$root/packaging/debian/$maintainer_script" "$deb_root/DEBIAN/$maintainer_script"
done
dpkg-deb --root-owner-group --build "$deb_root" "$output_dir/veloos_${version}_${deb_arch}.deb"

if [ -z "$skip_rpm" ]; then
	rpm_top="$work/rpm"
	mkdir -p "$rpm_top/BUILD" "$rpm_top/BUILDROOT" "$rpm_top/RPMS" "$rpm_top/SOURCES" "$rpm_top/SPECS" "$rpm_top/SRPMS"
	install -m 0755 "$bundle/bin/velod" "$rpm_top/SOURCES/velod"
	install -m 0755 "$bundle/bin/veloctl" "$rpm_top/SOURCES/veloctl"
	install -m 0644 "$root/packaging/systemd/velod.service" "$rpm_top/SOURCES/velod.service"
	for file in $legal_files; do
		install -m 0644 "$bundle/$file" "$rpm_top/SOURCES/$file"
	done
	if [ "$rpm_mode" = native ]; then
		rpmbuild -bb --target "$rpm_arch" --define "_topdir $rpm_top" \
			--define "pkg_version $version" --define "rpm_arch $rpm_arch" "$root/packaging/rpm/veloos.spec"
	else
		install -m 0644 "$root/packaging/rpm/veloos.spec" "$rpm_top/SPECS/veloos.spec"
		image=${RPM_BUILD_IMAGE:-docker.io/library/almalinux:9}
		echo "Building the RPM in $image with $container_tool (host is not RPM-based)"
		"$container_tool" run --rm --platform "linux/$goarch" -v "$rpm_top:/rpm:Z" "$image" sh -ec "
			dnf -y -q install rpm-build systemd-rpm-macros >/dev/null
			rpmbuild -bb --target '$rpm_arch' --define '_topdir /rpm' \
				--define 'pkg_version $version' --define 'rpm_arch $rpm_arch' /rpm/SPECS/veloos.spec
			chown -R \$(stat -c %u:%g /rpm) /rpm/RPMS"
	fi
	find "$rpm_top/RPMS" -type f -name '*.rpm' -exec cp {} "$output_dir/" \;
fi

(cd "$output_dir" && rm -f SHA256SUMS && sha256sum -- *.tar.gz *.deb $(ls -- *.rpm 2>/dev/null) > SHA256SUMS)
echo "Created release artifacts and SHA256SUMS in $output_dir"
