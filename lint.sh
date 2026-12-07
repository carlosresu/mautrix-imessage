#!/bin/bash
# Run golangci-lint with the repository's .golangci.yml. Extra arguments are
# passed to `golangci-lint run` (default: ./...).
set -euo pipefail

if [[ $(arch) == "arm64" && -d /opt/homebrew ]]; then
	if [[ -z "${LIBRARY_PATH:-}" ]]; then
		export LIBRARY_PATH=/opt/homebrew/lib
	fi
	if [[ -z "${CPATH:-}" ]]; then
		export CPATH=/opt/homebrew/include
	fi
fi

lint=golangci-lint
if ! command -v "$lint" >/dev/null && [[ -x "$(go env GOPATH)/bin/golangci-lint" ]]; then
	lint="$(go env GOPATH)/bin/golangci-lint"
fi

if [[ $# -eq 0 ]]; then
	exec "$lint" run ./...
fi

exec "$lint" run "$@"
