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

# Use the first golangci-lint of the pinned version: the one on PATH, then
# where `go install` puts it (GOBIN, else GOPATH/bin). Checking the go install
# locations too means installing the pinned version works even when PATH has
# another one, such as from Homebrew.
candidates=()
if on_path=$(command -v golangci-lint); then
	candidates+=("$on_path")
fi
if command -v go >/dev/null; then
	gobin=$(go env GOBIN)
	candidates+=("${gobin:-$(go env GOPATH)/bin}/golangci-lint")
fi

lint=
found=()
for candidate in ${candidates[@]+"${candidates[@]}"}; do
	[[ -x $candidate ]] || continue
	version=$("$candidate" version --short 2>/dev/null || true)
	if [[ $version == "$GOLANGCI_LINT_VERSION" ]]; then
		lint=$candidate
		break
	fi
	found+=("$candidate (${version:-unknown version})")
done

if [[ -z $lint ]]; then
	if ((${#found[@]} == 0)); then
		echo "golangci-lint v$GOLANGCI_LINT_VERSION is not installed." >&2
	else
		echo "This repository uses golangci-lint v$GOLANGCI_LINT_VERSION (as CI does), but found only:" >&2
		printf '  %s\n' "${found[@]}" >&2
	fi
	echo "Install it with:" >&2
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
