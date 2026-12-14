#!/usr/bin/env bash
# Build the static linux/amd64 binaries the VM tests copy into the VM and
# its images, into ./bin next to this script.
#
#   woodhouse-core, whctl,
#   fakeagent               this repo
#   whcatalogue             $WOODHOUSE_SIGN_DIR (default: ../woodhouse-sign)
#   woodhouse-rako          $WOODHOUSE_RAKO_DIR (default: ../woodhouse-rako)
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
sign_dir="${WOODHOUSE_SIGN_DIR:-$repo/../woodhouse-sign}"
rako_dir="${WOODHOUSE_RAKO_DIR:-$repo/../woodhouse-rako}"
out="$here/bin"

export CGO_ENABLED=0 GOOS=linux GOARCH=amd64
mkdir -p "$out"

build() { # dir package output [go build args...]
  local dir=$1 pkg=$2 name=$3
  shift 3
  echo "building $name from $dir ($pkg)"
  (cd "$dir" && go build -trimpath "$@" -o "$out/$name" "$pkg")
}

build "$repo" ./cmd/woodhouse-core woodhouse-core
build "$repo" ./cmd/whctl whctl
build "$repo" ./test/vm/fakeagent fakeagent
build "$sign_dir" ./cmd/whcatalogue whcatalogue
build "$rako_dir" . woodhouse-rako -ldflags "-X main.version=0.1.1"

ls -l "$out"
