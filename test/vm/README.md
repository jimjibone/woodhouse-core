# VM tests for the client installer

NixOS VM tests (x86_64-linux, KVM) for the installer in
`cmd/woodhouse-core/installer`. Each VM has rootless podman (user `woodhouse`,
uid 900, which runs core), rootful Docker, a local registry on
`localhost:5000` and a signed test catalogue served on `127.0.0.1:8088`.
Core is run as uid 900 with `XDG_RUNTIME_DIR=/run/user/900`, so client
sockets live in `/run/user/900/woodhouse/clients/<id>/`.

| Check | Internet | Covers |
|---|---|---|
| `offline` | no | Install, configure, stop/start, adoption after a core restart, recreate after the container is removed, and uninstall (keep, delete, refused without a choice) on podman and Docker, with a stand-in client. Container settings: sandbox, read-only bind of the client dir at `/run/woodhouse`, `WOODHOUSE_CORE_ADDR` and `WOODHOUSE_PAIR_TOKEN_FILE`, `NetworkMode: none` for `network: none`, no host-gateway extra hosts. Client socket and `pair-token` (`whpt_` prefix) exist while installed, and the dir is gone after uninstall. Client firewall ports: `GetFirewall` lists the rules of installed clients (self-managed core: mode MANUAL), a stopped client keeps them, a core restart keeps them, an install that clashes with an installed client's port is refused naming the holder, and uninstall (keep or delete) removes them. |
| `pairing` | no | The real Rako bridge image pairs itself with the install token and connects, with no pairing request shown. Container restart and core restart reconnect without a token; uninstall keeping data leaves the record and volume and a reinstall reconnects without a token; uninstall deleting data removes container, volume, client record and socket dir. Rako's `permissions.ports` (UDP 9761) is listed as a firewall rule while it is installed and gone after uninstall. Podman runs the full sequence; Docker runs install, pair and delete. |
| `updates` | no | In-place client updates (CLIENT-STORE-PLAN section 10) on podman and Docker, with the real Rako bridge behind a wrapper (six images, 0.1.0 to 0.1.5, one of them never connecting) so the health check has a connection to watch. Core runs with `installer.updates` shortened (window always open, 5s checks, connect 30s, stable 15s) and refreshes the catalogue every 5s, so the test republishes it with newer versions. Covers: the update window set, read back and refused when too short (SystemService, answered by core with no agent); an automatic update with no growth (previous version and snapshot recorded, reconnect, `/data` intact and owned by 65532); a version adding a UDP port needing approval, waiting, then applying with `accept_permissions` and opening the port; a version that never connects rolled back automatically with `/data` restored, not retried, a newer version then applied; a core restart in the middle of a good and of a failing update; dismiss hiding a version and a newer one showing again (also across a core restart); a manual update replacing the snapshot and a manual rollback restoring it. Takes about 35 minutes per engine. It also logs `FINDING:` lines (podman and Docker `/system/df` volume size, snapshot tar contents). |
| `tasmota` | no | The real Tasmota bridge run by hand (pairing approved by a user), then taken over by an install with its old client id, on podman and Docker, against fake Tasmota devices in a network namespace. Covers: the devices, their zone, label and favourite survive although the container starts with an empty store, also for a device that is off at the time; a manual scan finds that device; the device address setting reaches a routed network; settings the schema refuses do not unpair the old client; the old process cannot come back; SIGTERM gives exit code 0; no firewall ports. Takes about 20 minutes. |
| `shelly` | no | The real Shelly bridge run by hand, then taken over by an install with its old client id, on podman and Docker, with avahi running as on woodhouse-os and fake Shelly Plus Plug UK devices (`fake-shelly.py`: Gen 2 HTTP and WebSocket RPC, mDNS responder) in a network namespace. Covers: discovery by mDNS beside avahi, and avahi still browsing and resolving with the bridge running; the devices, their zone, label and favourite survive the takeover; a device that was off at the time is found again by mDNS; the debug setting; refused settings do not unpair the old client; the old process cannot come back; SIGTERM gives exit code 0; no firewall ports. Takes about 20 minutes. |
| `zigbee` | no | The real Zigbee bridge run by hand, then taken over by an install with its old client id, on podman and Docker, against a fake zigbee2mqtt (`fake-z2m.py`: the frontend WebSocket at `/api` with a dimmable light and a plug) in a network namespace. The installed bridge has the engine's default network (permission `outbound`, not host) and reaches the fake through the engine's NAT. Covers: the devices (`zigbee` plus the IEEE address) online after pairing; their zone, label and favourite surviving the takeover; refused settings not unpairing the old client; a command from core (switch, brightness) reaching the fake and a change at the fake reaching core; the bridge reconnecting after the fake drops its WebSocket; the debug setting; the old process unable to come back; the container's network mode not host or none; SIGTERM giving exit code 0; no firewall ports. Takes about 20 minutes. |
| `companions-podman`, `companions-docker` | no | A client with a helper container turned on and off by its config: approval, private network and alias, the helper's sandbox and env, adoption after a core restart, stop/start/restart, an update that snapshots both data volumes, rollback when the new helper exits, a removed network, a reboot, a companion with a serial device given as a link and then unplugged, its status and logs over the API, uninstall keeping and deleting data. |
| `osupdate` | no | OS updates (SystemService) through core against `fakeagent`: a check finds a version, the install goes through downloading (with progress), installing, rebooting and trial to the new version, client updates held meanwhile; with `-hold-reboot` the version waits, installed, until a reboot. Also refusals (nothing to install, a second install) and the automatic-updates switch. |
| `live` | yes | The real beta catalogue verifies with the built-in key; raw pull streams and pull progress against GHCR on both engines; the newest published Rako release pairs itself with the install token and connects. |

## Running

On a Linux build host with nix (flakes enabled) and KVM:

    ./build-bins.sh            # locally: static linux/amd64 binaries into ./bin
    # copy test/vm (including bin/) to the host, then there:
    nix build -L path:.#checks.x86_64-linux.offline
    nix build -L path:.#checks.x86_64-linux.pairing
    nix build -L path:.#checks.x86_64-linux.updates
    nix build -L path:.#checks.x86_64-linux.tasmota
    nix build -L path:.#checks.x86_64-linux.shelly
    nix build -L path:.#checks.x86_64-linux.zigbee
    nix build -L path:.#checks.x86_64-linux.osupdate

`build-bins.sh` builds `woodhouse-core` and `whctl` from this repo,
`whcatalogue` from `../woodhouse-sign` (override with `WOODHOUSE_SIGN_DIR`),
`woodhouse-rako` from `../woodhouse-rako` (`WOODHOUSE_RAKO_DIR`),
`woodhouse-tasmota` from `../woodhouse-tasmota` (`WOODHOUSE_TASMOTA_DIR`) and
`woodhouse-shelly` from `../woodhouse-shelly` (`WOODHOUSE_SHELLY_DIR`) and
`woodhouse-zigbee` from `../woodhouse-zigbee` (`WOODHOUSE_ZIGBEE_DIR`). The core
binary embeds the web UI, so build it first if it has changed.

`path:` is needed because `bin/` is git-ignored.

`live` needs internet, which the build sandbox does not give. Build the
driver and run it outside the sandbox, with `TMPDIR` set to a directory with
enough space for the VM disk:

    nix build -L path:.#checks.x86_64-linux.live.driver
    TMPDIR=/path/with/space ./result/bin/nixos-test-driver

## Webui stage

`webui` boots the VM with a test catalogue (a stand-in client whose
settings schema uses every keyword the settings form supports, one with
network none, one with companions, and the Rako bridge) and core on rootless podman, then waits up
to six hours. Core's web port is forwarded to the host's 127.0.0.1:14080.
Build the webui first (`npm run build` in `webui/`), since
`build-bins.sh` embeds whatever `webui/build` holds.

    nix build -L path:.#checks.x86_64-linux.webui.driver
    TMPDIR=/path/with/space ./result/bin/nixos-test-driver

From the machine with the browser: `ssh -L 14080:127.0.0.1:14080 <host>`,
then open http://127.0.0.1:14080 and log in as `admin` with the password in
`common.py`. To change the VM's state, write a command into the driver's
shared dir on the host, `$XDG_RUNTIME_DIR/shared-xchg/cmd` (`stop-engine`,
`start-engine`, `core-log`, `core-stacks`, `disable-installer`, `enable-installer`, `os-managed`, `self-managed`, `install-ports-old`, `install-update-fixtures`, `agent-log`, `stop`); the result
appears in `out` next to it.

Two update fixtures are installed at start, at 0.1.0 and running the real
Rako bridge so they connect: `woodhouse-testclient-update` is offered 0.1.1,
which asks for nothing new, with automatic updates off so it stays
"available"; `woodhouse-testclient-update-approval` is offered 0.1.2, which
adds UDP port 9770, so it needs approval. `install-update-fixtures` installs
them again after an uninstall.

`os-managed` restarts core with `--agent-socket` pointing at `fakeagent`, a
stand-in for woodhouse-agent that accepts client firewall rules (refusing
ports below 1024, as the real agent refuses OS ports) and appends each set it
receives to `/tmp/fakeagent.log` (`agent-log` copies it to the shared dir).
It also plays the OS updater: "Check" on the System page finds 2027.01.1 and
"Install" goes through each phase to it, six seconds a stage.
That shows the web UI's woodhouse-os wording; `self-managed` goes back to the
rules-to-apply-by-hand view. `install-ports-old` installs the ports test
client at 1.0.0, whose ports the clash test client then collides with.

## Files

- `flake.nix`: the VM, the test images (stand-in client, Rako) and the checks.
- `common.py`: helpers, prepended to each script by the flake.
- `offline.py`, `pairing.py`, `updates.py`, `companions.py`, `tasmota.py`, `shelly.py`, `zigbee.py`, `osupdate.py`, `live.py`: the test scripts; `webui.py`: the
  webui stage.
- `rako-client.json`: copy of `woodhouse-rako/woodhouse-client.json`, used as
  the Rako image's `io.woodhouse.client` label and its catalogue manifest.
  Refresh it when Rako's manifest changes.
- `tasmota-client.json`: the same for Tasmota, from
  `woodhouse-tasmota/woodhouse-client.json`, `shelly-client.json` from
  `woodhouse-shelly/woodhouse-client.json` and `zigbee-client.json` from
  `woodhouse-zigbee/woodhouse-client.json`.
- `fake-shelly.py`: fake Shelly Plus devices for the `shelly` check.
- `fake-z2m.py`: fake zigbee2mqtt (WebSocket and a test HTTP API) for the
  `zigbee` check.
- `fakeagent/`: the stand-in agent of the webui stage and `osupdate`.
- `build-bins.sh`: builds `bin/`.
