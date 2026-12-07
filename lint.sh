#!/bin/bash
# Run golangci-lint with the repository's .golangci.yml. Extra arguments are
# passed to `golangci-lint run` (default: ./...).
#
# GOLANGCI_LINT_VERSION is the single source of the linter version: CI reads it
# with `./lint.sh --print-version`, so local runs and CI always agree.
set -euo pipefail

GOLANGCI_LINT_VERSION=2.15.0

if [[ ${1:-} == --print-version ]]; then
	echo "v$GOLANGCI_LINT_VERSION"
	exit 0
fi

install_hint="go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$GOLANGCI_LINT_VERSION"

lint=golangci-lint
if ! command -v "$lint" >/dev/null; then
	lint="$(go env GOPATH 2>/dev/null || true)/bin/golangci-lint"
	if [[ ! -x $lint ]]; then
		echo "golangci-lint v$GOLANGCI_LINT_VERSION is not installed. Install it with:" >&2
		echo "  $install_hint" >&2
		exit 1
	fi
fi

found=$("$lint" version --short 2>/dev/null || true)
if [[ $found != "$GOLANGCI_LINT_VERSION" ]]; then
	echo "$lint is version ${found:-unknown}, but this repository uses v$GOLANGCI_LINT_VERSION (as CI does). Install it with:" >&2
	echo "  $install_hint" >&2
	exit 1
fi

if [[ $(arch) == "arm64" && -d /opt/homebrew ]]; then
	if [[ -z "${LIBRARY_PATH:-}" ]]; then
		export LIBRARY_PATH=/opt/homebrew/lib
	fi
	if [[ -z "${CPATH:-}" ]]; then
		export CPATH=/opt/homebrew/include
	fi
fi

if [[ $# -eq 0 ]]; then
	exec "$lint" run ./...
fi

exec "$lint" run "$@"
