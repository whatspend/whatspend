#!/bin/sh
# Writes THIRD_PARTY_LICENSES.txt: the license and notice files of Go and
# of every module compiled into whatspend. The release archives ship it,
# as the Apache and MIT licenses of those modules require.
set -eu

go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' . | sort -u > licenses.tmp
trap 'rm -f licenses.tmp' EXIT

{
	echo "whatspend includes the following third-party software."
	printf '\n==== Go standard library %s\n\n' "$(go env GOVERSION)"
	# Homebrew keeps Go's license beside GOROOT rather than in it.
	goroot=$(go env GOROOT)
	if [ -f "$goroot/LICENSE" ]; then cat "$goroot/LICENSE"; else cat "$goroot/../LICENSE"; fi
	while read -r path ver dir; do
		printf '\n==== %s %s\n' "$path" "$ver"
		found=
		# Some modules live in a folder of a larger repository and keep
		# their license one level up.
		for d in "$dir" "$(dirname "$dir")"; do
			for f in "$d"/LICENSE* "$d"/LICENCE* "$d"/COPYING* "$d"/NOTICE*; do
				[ -f "$f" ] || continue
				printf '\n'
				cat "$f"
				found=1
			done
			[ -z "$found" ] || break
		done
		if [ -z "$found" ]; then
			echo "no license file found for $path" >&2
			exit 1
		fi
	done < licenses.tmp
} > THIRD_PARTY_LICENSES.txt
