#!/usr/bin/env bash
# Syntax only. ADR 0140 also requires check-stability.sh for v0.1.0.
set -euo pipefail

id='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
if [[ "${1-}" != v0.1.0 && ! "${1-}" =~ ^v0\.0\.0-${id}(\.${id})*$ && ! "${1-}" =~ ^v0\.1\.0-rc\.[1-9][0-9]*$ ]]; then
	echo "refusing tag ${1-}: expected v0.0.0-<pre-release>, v0.1.0-rc.N or v0.1.0" >&2
	exit 1
fi
