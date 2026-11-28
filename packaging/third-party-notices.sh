#!/bin/sh
# Writes the licenses and notices of everything compiled into velod and
# veloctl for linux/GOARCH: the Go standard library and each non-main module.
# Fails if a module has no license file, so a new dependency cannot ship
# without one.
set -eu

[ "$#" -eq 1 ] || { echo "Usage: $0 OUTPUT_FILE" >&2; exit 2; }
output=$1
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
goarch=${GOARCH:-$(go env GOARCH)}
modules=$(mktemp)
trap 'rm -f "$modules"' EXIT

cd "$root"
GOOS=linux GOARCH="$goarch" CGO_ENABLED=0 go list -deps \
	-f '{{with .Module}}{{if not .Main}}{{.Path}}	{{.Version}}	{{.Dir}}{{end}}{{end}}' \
	./cmd/velod ./cmd/veloctl | sort -u > "$modules"

{
	echo "Third-party software in VeloOS velod and veloctl"
	echo
	echo "These binaries are built with Go $(go env GOVERSION | sed 's/^go//') and"
	echo "include the following modules. Each section reproduces the module's"
	echo "license and notice files."
	echo
	echo "================================================================"
	echo "Go standard library and runtime ($(go env GOVERSION))"
	echo "================================================================"
	echo
	cat "$(go env GOROOT)/LICENSE"
	while IFS='	' read -r path version dir; do
		[ -n "$path" ] || continue
		[ -n "$dir" ] && [ -d "$dir" ] || { echo "module $path $version is not in the module cache; run go mod download" >&2; exit 1; }
		files=$(find "$dir" -maxdepth 1 -type f \( -iname 'LICENSE*' -o -iname 'LICENCE*' -o -iname 'COPYING*' -o -iname 'NOTICE*' -o -iname 'PATENTS*' \) | sort)
		[ -n "$files" ] || { echo "module $path $version has no license file" >&2; exit 1; }
		echo
		echo "================================================================"
		echo "$path $version"
		echo "================================================================"
		for file in $files; do
			echo
			echo "--- $(basename "$file") ---"
			echo
			cat "$file"
		done
	done < "$modules"
} > "$output"
echo "Wrote notices for $(grep -c . "$modules") modules and the Go standard library to $output" >&2
