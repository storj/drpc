#!/usr/bin/env bash

# Build the package and dev shell, check the shell's Go version against
# go.mod and run the linters. Run this after changing the Go version or the
# flake.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

# the go line of go.mod, as goMAJOR.MINOR.
want=
while read -r directive version _; do
	if [ "${directive}" == "go" ]; then
		IFS=. read -r major minor _ <<<"${version}"
		want="go${major}.${minor}"
		break
	fi
done <go.mod
if [ -z "${want}" ]; then
	echo "go.mod has no go line" >&2
	exit 1
fi

nix build --no-link .

# Disable toolchain downloads to check the Go version in the shell.
got=$(nix develop --command env GOTOOLCHAIN=local go env GOVERSION)
case "${got}" in
	"${want}" | "${want}".*) ;;
	*)
		echo "nix develop provides ${got}, but go.mod requires ${want}" >&2
		exit 1
		;;
esac

nix develop --command make lint
