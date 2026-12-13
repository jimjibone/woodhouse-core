# VM tests for the client installer

NixOS VM tests (x86_64-linux, KVM) for the installer in
`cmd/woodhouse-core/installer`. Each VM has rootless podman (user `woodhouse`,
uid 900, which runs core), rootful Docker, a local registry on
`localhost:5000` and a signed test catalogue served on `127.0.0.1:8088`.
Core is run as uid 900 with `XDG_RUNTIME_DIR=/run/user/900`, so client
sockets live in `/run/user/900/woodhouse/clients/<id>/`.

| Check | Internet | Covers |
|---|---|---|
| `offline` | no | Install, configure, stop/start, adoption after a core restart, recreate after the container is removed, and uninstall (keep, delete, refused without a choice) on podman and Docker, with a stand-in client. Container settings: sandbox, read-only bind of the client dir at `/run/woodhouse`, `WOODHOUSE_CORE_ADDR` and `WOODHOUSE_PAIR_TOKEN_FILE`, `NetworkMode: none` for `network: none`, no host-gateway extra hosts. Client socket and `pair-token` (`whpt_` prefix) exist while installed, and the dir is gone after uninstall. |
| `pairing` | no | The real Rako bridge image pairs itself with the install token and connects, with no pairing request shown. Container restart and core restart reconnect without a token; uninstall keeping data leaves the record and volume and a reinstall reconnects without a token; uninstall deleting data removes container, volume, client record and socket dir. Podman runs the full sequence; Docker runs install, pair and delete. |
| `live` | yes | The real beta catalogue verifies with the built-in key; raw pull streams and pull progress against GHCR on both engines; the newest published Rako release pairs itself with the install token and connects. |

## Running

On a Linux build host with nix (flakes enabled) and KVM:

    ./build-bins.sh            # locally: static linux/amd64 binaries into ./bin
    # copy test/vm (including bin/) to the host, then there:
    nix build -L path:.#checks.x86_64-linux.offline
    nix build -L path:.#checks.x86_64-linux.pairing

`build-bins.sh` builds `woodhouse-core` and `whctl` from this repo,
`whcatalogue` from `../woodhouse-sign` (override with `WOODHOUSE_SIGN_DIR`)
and `woodhouse-rako` from `../woodhouse-rako` (`WOODHOUSE_RAKO_DIR`). The core
binary embeds the web UI, so build it first if it has changed.

`path:` is needed because `bin/` is git-ignored.

`live` needs internet, which the build sandbox does not give. Build the
driver and run it outside the sandbox, with `TMPDIR` set to a directory with
enough space for the VM disk:

    nix build -L path:.#checks.x86_64-linux.live.driver
    TMPDIR=/path/with/space ./result/bin/nixos-test-driver

## Files

- `flake.nix`: the VM, the test images (stand-in client, Rako) and the checks.
- `common.py`: helpers, prepended to each script by the flake.
- `offline.py`, `pairing.py`, `live.py`: the test scripts.
- `rako-client.json`: copy of `woodhouse-rako/woodhouse-client.json`, used as
  the Rako image's `io.woodhouse.client` label and its catalogue manifest.
  Refresh it when Rako's manifest changes.
- `build-bins.sh`: builds `bin/`.
