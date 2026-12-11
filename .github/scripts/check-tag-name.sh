#!/usr/bin/env bash
# Accepts only v0.0.0-<pre-release> under the SemVer 2.0.0 grammar (ADR 0003, ADR 0015).
set -euo pipefail

id='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
if [[ ! "${1-}" =~ ^v0\.0\.0-${id}(\.${id})*$ ]]; then
	echo "refusing tag ${1-}: releases before v0.1.0 are v0.0.0-<pre-release>" >&2
	exit 1
fi
