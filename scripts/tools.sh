#!/usr/bin/env bash
# Install the pinned tools in .bin for local, CI and Nix builds. Keeping
# tool dependencies in scripts/tools.mod leaves them out of drpc's go.mod.

set -euo pipefail

ROOT="$( cd "$( dirname "${BASH_SOURCE[0]}" )/.." && pwd )"
cd "${ROOT}"
GOFLAGS= go build -modfile=scripts/tools.mod -o .bin/ tool
