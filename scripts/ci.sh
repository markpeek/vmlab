#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
GO=${GO:-go}
export CGO_ENABLED=1
case "$(uname -sm)" in 'FreeBSD amd64') ;; *) echo 'Production checks require FreeBSD/amd64' >&2; exit 1;; esac
[ "$($GO env GOVERSION)" = go1.27.3 ] || { echo 'Go 1.27.3 required' >&2; exit 1; }
golangci-lint version | grep -q 'version 2\.15\.0 ' || { echo 'golangci-lint 2.15.0 required' >&2; exit 1; }
golangci-lint config verify
files=$($GO -C tools tool goimports -l ../cmd ../internal ../tests)
[ -z "$files" ] || { printf 'Formatting required:\n%s\n' "$files" >&2; exit 1; }
$GO mod tidy -diff
$GO -C tools mod tidy -diff
$GO mod verify
$GO -C tools mod verify
$GO vet ./...
golangci-lint run
mkdir -p coverage
$GO test -count=1 -race -exec "$(pwd)/scripts/test-exec.sh" -covermode=atomic -coverprofile=coverage/coverage.out ./...
$GO tool cover -html=coverage/coverage.out -o coverage/coverage.html
$GO test -tags=lab -run '^$' ./tests
$GO -C tools tool govulncheck -C .. ./...
mkdir -p bin
$GO build -trimpath -o bin/ ./cmd/...
