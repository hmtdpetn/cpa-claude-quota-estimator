#!/usr/bin/env bash
# Runs inside golang:1.26.8-bookworm (linux/amd64). Tests, builds the c-shared
# plugin, and verifies the artifact. Never touches any server.
set -euo pipefail
cd /src

echo "== toolchain"
go version
gcc --version | head -1
ldd --version | head -1

mkdir -p dist
export GOFLAGS=-buildvcs=false
export CGO_ENABLED=1 GOOS=linux GOARCH=amd64

echo "== go mod tidy / vet"
go mod tidy
go vet ./...

echo "== unit tests"
go test -count=1 -race -v ./... 2>&1 | tee dist/test-output.txt | grep -E '^(=== RUN|--- (PASS|FAIL)|PASS|FAIL|ok)' | grep -v '=== RUN' || true
if grep -q -- '--- FAIL' dist/test-output.txt || ! grep -q '^ok' dist/test-output.txt; then
  echo "TESTS FAILED"
  exit 1
fi

echo "== build"
mkdir -p dist
go build -buildmode=c-shared -trimpath -ldflags='-s -w -buildid=' -o dist/cpa-claude-quota-estimator.so .
rm -f dist/cpa-claude-quota-estimator.h

echo "== verify"
so=dist/cpa-claude-quota-estimator.so
if ! command -v file >/dev/null; then
  # Only inside this disposable local build container.
  apt-get update -qq >/dev/null && apt-get install -y -qq file >/dev/null
fi
file "$so"
readelf -h "$so" | grep -E 'Class|Machine|Type'
echo "-- dynamic dependencies"
readelf -d "$so" | grep NEEDED
echo "-- highest GLIBC symbol version required"
objdump -T "$so" | grep -o 'GLIBC_[0-9.]*' | sort -uV | tail -1
echo "-- exported plugin entry point"
nm -D --defined-only "$so" | grep -E ' cliproxy_plugin_init$'
ls -l "$so"
(cd dist && sha256sum cpa-claude-quota-estimator.so | tee cpa-claude-quota-estimator.so.sha256)

echo "== ABI smoke test (dlopen like CPA, fake host, no network)"
gcc -O2 -Wall -o /tmp/abi_smoke scripts/abi_smoke.c -ldl
/tmp/abi_smoke "$PWD/$so" | tee dist/abi-smoke-output.txt
