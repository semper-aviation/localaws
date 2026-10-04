#!/usr/bin/env bash
# Builds and tests localaws. Uses a local Go toolchain when there is one,
# otherwise the official golang image, so Go does not need to be installed.
#
#   ./dev.sh test [go test flags]   go vet + tests
#   ./dev.sh build                  bin/localaws
#   ./dev.sh <localaws args>        build if stale, then run
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
bin="$here/bin/localaws"
go_image="golang:1.25"
version="$(git -C "$here" describe --tags --always --dirty 2>/dev/null || echo dev)"

# go_for_host runs a go command whose output must run on this machine.
go_for_host() {
  if command -v go >/dev/null 2>&1; then
    (cd "$here" && go "$@")
    return
  fi
  local os arch
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  arch="$(uname -m)"
  case "$arch" in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; esac
  docker run --rm \
    -v "$here":/src -w /src \
    -v localaws-gomod:/go/pkg/mod -v localaws-gocache:/root/.cache/go-build \
    -e CGO_ENABLED=0 -e GOOS="$os" -e GOARCH="$arch" \
    "$go_image" go "$@"
}

build() {
  go_for_host build -ldflags "-s -w -X main.version=$version" -o bin/localaws .
}

case "${1:-}" in
  test)
    shift
    if command -v go >/dev/null 2>&1; then
      (cd "$here" && go vet ./... && go test ./... "$@")
      exit
    fi
    # Compile each package's tests in Docker for this machine, then run them
    # here, where node is: the Lambda tests start real Node processes.
    # A compiled test binary takes -test.run rather than go test's -run, and
    # build flags such as -race belong to the compile.
    build_flags=()
    test_flags=()
    for arg in "$@"; do
      case "$arg" in
        -race | -cover | -tags=* | -ldflags=*) build_flags+=("$arg") ;;
        -run | -run=* | -skip | -skip=* | -v | -v=* | -count | -count=* | -timeout | -timeout=* | \
          -short | -failfast | -parallel | -parallel=* | -cpu | -cpu=* | -list | -list=* | \
          -bench | -bench=* | -benchtime | -benchtime=* | -benchmem | -shuffle | -shuffle=*)
          test_flags+=("-test.${arg#-}") ;;
        *) test_flags+=("$arg") ;;
      esac
    done
    rm -rf "$here/bin/tests"
    go_for_host vet ./...
    go_for_host test ${build_flags[@]+"${build_flags[@]}"} -c -o bin/tests/ ./...
    status=0
    for test_bin in "$here"/bin/tests/*.test; do
      pkg="$(basename "$test_bin" .test)"
      dir="$(find "$here/internal" -type d -name "$pkg" | head -1)"
      # The root package's binary is named after the module, not a directory.
      [ -n "$dir" ] || dir="$here"
      if (cd "$dir" && "$test_bin" ${test_flags[@]+"${test_flags[@]}"} >"$here/bin/tests/$pkg.log" 2>&1); then
        echo "ok    $pkg"
      else
        echo "FAIL  $pkg"
        cat "$here/bin/tests/$pkg.log"
        status=1
      fi
    done
    exit $status
    ;;
  build)
    build
    exit
    ;;
esac

# Only the sources: a data directory inside the repo holds files (runtime/
# bootstrap.cjs, rewritten at every start) that would always look newer.
if [ ! -x "$bin" ] || [ -n "$(find "$here"/*.go "$here/go.mod" "$here/go.sum" "$here/internal" -newer "$bin" \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -name '*.sql' -o -name '*.cjs' -o -name '*.html' \) -print -quit)" ]; then
  echo "localaws: building bin/localaws" >&2
  build
fi
exec "$bin" "$@"
