#!/usr/bin/env bash
# Build the static linux/amd64 binaries the VM tests copy into the VM and
# its images, into ./bin next to this script.
#
#   woodhouse-core, whctl,
#   fakeagent               this repo
#   whcatalogue             $WOODHOUSE_SIGN_DIR (default: ../woodhouse-sign)
#   woodhouse-rako          $WOODHOUSE_RAKO_DIR (default: ../woodhouse-rako)
#   woodhouse-tasmota       $WOODHOUSE_TASMOTA_DIR (default: ../woodhouse-tasmota)
#   woodhouse-shelly        $WOODHOUSE_SHELLY_DIR (default: ../woodhouse-shelly)
#   woodhouse-zigbee        $WOODHOUSE_ZIGBEE_DIR (default: ../woodhouse-zigbee)
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
sign_dir="${WOODHOUSE_SIGN_DIR:-$repo/../woodhouse-sign}"
rako_dir="${WOODHOUSE_RAKO_DIR:-$repo/../woodhouse-rako}"
tasmota_dir="${WOODHOUSE_TASMOTA_DIR:-$repo/../woodhouse-tasmota}"
shelly_dir="${WOODHOUSE_SHELLY_DIR:-$repo/../woodhouse-shelly}"
zigbee_dir="${WOODHOUSE_ZIGBEE_DIR:-$repo/../woodhouse-zigbee}"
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
build "$tasmota_dir" . woodhouse-tasmota -ldflags "-X main.version=0.1.0"
build "$shelly_dir" . woodhouse-shelly -ldflags "-X main.version=0.1.0"
build "$zigbee_dir" . woodhouse-zigbee -ldflags "-X main.version=0.1.0"

ls -l "$out"
