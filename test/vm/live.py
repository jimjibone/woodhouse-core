# Runs with common.py prepended.
#
# Live check against the real beta catalogue and GHCR. Needs internet, so it
# is run through the test driver outside the build sandbox.
#
# 1. The real beta catalogue verifies with core's built-in key.
# 2. Raw /images/create streams from both engines are captured, to see the
#    layer ids and statuses pull progress has to match.
# 3. A copy of the beta channel with layer sizes backfilled (whcatalogue
#    layers, signed with a test key) is served locally; rako is installed on
#    podman and on Docker while ListInstalled is sampled for pull progress.
# 4. The installed release pairs by itself with its install token and stays
#    connected, then is uninstalled with its data deleted.

CLIENT = "woodhouse-rako"
BETA = "https://raw.githubusercontent.com/woodhouseio/woodhouse-catalogue/main/channels/beta/index.json"
SOCKETS = {name: v[0] for name, v in ENGINES.items()}
PORTS = {name: v[1:] for name, v in ENGINES.items()}


def start_live_core(engine, cfg_extra, profile=None):
    api, web = PORTS[engine]
    d = f"{HOME}/core-{engine}"
    cfg = {"server": {"api-addr": f":{api}", "web-addr": f":{web}"}, "history": {"enabled": False}}
    cfg.update(cfg_extra)
    as_wh(f"mkdir -p {d}/db && echo {shlex.quote(json.dumps(cfg))} > {d}/woodhouse.json")
    sock = "" if engine == "podman" else f"--container-socket {SOCKETS[engine]}"
    machine.succeed(
        f"systemd-run --collect --unit=core-{engine} --uid={UID} --gid={UID} -p WorkingDirectory={d} "
        f"-E XDG_RUNTIME_DIR={RUNTIME} -E HOME={HOME} "
        f"woodhouse-core --config {d}/woodhouse.json --config-dir {d}/db {sock}"
    )
    machine.wait_for_open_port(api, timeout=60)
    as_wh(f"echo {PASSWORD} | whctl -p {profile or engine} login -s localhost:{api} -u admin --password-stdin -y 2>&1")


boot_vm()
machine.wait_until_succeeds(f"curl -sf -o /dev/null {BETA}", timeout=60)
machine.log(machine.succeed("docker version --format '{{.Server.Version}}'; docker info --format '{{.Driver}} {{json .DriverStatus}}'"))
machine.log(as_wh("podman version --format '{{.Server.Version}}'"))

with subtest("live beta catalogue verifies with the built-in key"):
    start_live_core("podman", {})
    st = call_json("podman", "GetEngineStatus")
    assert st.get("available") is True and st.get("kind") == "ENGINE_KIND_PODMAN", st
    cat = call_json("podman", "GetCatalogue", {"refresh": True})
    assert cat.get("channel") == "beta", cat
    assert not get(cat, "lastError", "last_error"), cat
    ids = {c["id"] for c in cat["clients"]}
    assert {"woodhouse-rako", "woodhouse-sonos"} <= ids, ids
    rako = next(c for c in cat["clients"] if c["id"] == CLIENT)
    # Install picks the newest version.
    newest = max(rako["versions"], key=lambda v: tuple(int(x) for x in v["version"].split(".")))
    version, image = newest["version"], newest["image"]
    machine.log(f"newest {CLIENT}: {version} {image}")
    stop_core("podman")

# The amd64 layers of the image, from the registry.
raw_index = json.loads(machine.succeed(f"skopeo inspect --raw docker://{image}"))
amd64 = next(m for m in raw_index["manifests"] if m.get("platform", {}).get("architecture") == "amd64")
repo = image.split("@")[0]
raw_manifest = json.loads(machine.succeed(f"skopeo inspect --raw docker://{repo}@{amd64['digest']}"))
layers = [(l["digest"], l["size"]) for l in raw_manifest["layers"]]
layer_total = sum(s for _, s in layers)
machine.log(f"amd64 layers: {layers} total {layer_total}")

# Downloads are policed to 4 Mbit/s so the pulls last long enough to show
# progress (podman only reports bytes about once a second).
iface = machine.succeed("ip route show default | awk '{print $5; exit}'").strip()
machine.succeed(
    f"tc qdisc add dev {iface} handle ffff: ingress && "
    f"tc filter add dev {iface} parent ffff: protocol all u32 match u32 0 0 police rate 4mbit burst 64k drop flowid :1"
)

for engine in ("podman", "docker"):
    with subtest(f"raw pull stream on {engine}"):
        sock = SOCKETS[engine]
        out = f"/tmp/pull-{engine}.jsonl"
        as_wh(f"curl -sf --unix-socket {sock} -X POST 'http://d/images/create?fromImage={image}' > {out}")
        events = [json.loads(l) for l in machine.succeed(f"cat {out}").splitlines() if l.strip()]
        statuses = sorted({e.get("status", "") for e in events})
        ids = sorted({e.get("id", "") for e in events if e.get("id")})
        downloading = [e for e in events if e.get("status") == "Downloading"]
        machine.log(f"{engine}: {len(events)} events, statuses {statuses}")
        machine.log(f"{engine}: ids {ids}")
        machine.log(f"{engine}: first downloading {downloading[:2]} last {downloading[-1:]}")
        machine.log(f"{engine}: head {events[:4]}")
        hexes = [d.split(':')[1] for d, _ in layers]
        matched = {i for i in ids if any(h.startswith(i.removeprefix('sha256:')) for h in hexes)}
        machine.log(f"{engine}: ids matching a layer digest: {sorted(matched)}")
        # Remove it again so core pulls it from scratch.
        as_wh(f"curl -sf --unix-socket {sock} -X DELETE 'http://d/images/{image}?force=true' >/dev/null")

with subtest("local beta copy with layers"):
    machine.succeed("mkdir -p /srv/cat/channels/beta /srv/cat/keys")
    machine.succeed(f"curl -sf {BETA} -o /srv/cat/channels/beta/index.json")
    machine.succeed(f"curl -sf {BETA}.sig -o /srv/cat/channels/beta/index.json.sig")
    machine.succeed("whcatalogue keygen -dir /srv/cat/keys")
    # Backfills any version that lacks layers; signing again with the test
    # key covers a channel that needed none.
    machine.log(machine.succeed("whcatalogue layers -repo /srv/cat -channel beta -key /srv/cat/keys/catalogue.key 2>&1"))
    machine.succeed("whcatalogue sign -repo /srv/cat -channel beta -key /srv/cat/keys/catalogue.key")
    machine.succeed("whcatalogue verify -pub /srv/cat/keys/catalogue.pub /srv/cat/channels/beta/index.json")
    idx = json.loads(machine.succeed("cat /srv/cat/channels/beta/index.json"))
    v = next(v for v in next(c for c in idx["clients"] if c["id"] == CLIENT)["versions"] if v["version"] == version)
    got = [(l["digest"], l["size"]) for l in v["layers"]["linux/amd64"]]
    assert got == layers, (got, layers)
    machine.succeed("chmod -R a+rX /srv/cat")
    machine.succeed("systemd-run --unit=catalogue-http -p WorkingDirectory=/srv/cat python3 -m http.server 8088 --bind 127.0.0.1")
    machine.wait_until_succeeds("curl -sf http://127.0.0.1:8088/channels/beta/index.json.sig >/dev/null")

local_cat = {"installer": {
    "catalogue-url": "http://127.0.0.1:8088/channels/{channel}/index.json",
    "trusted-keys": ["/srv/cat/keys/catalogue.pub"],
}}

for engine in ("podman", "docker"):
    with subtest(f"pull progress on {engine}"):
        machine.succeed(f"rm -rf {HOME}/core-{engine}")
        start_live_core(engine, local_cat, profile=f"{engine}-local")
        cat = call_json(f"{engine}-local", "GetCatalogue", {"refresh": True})
        assert not get(cat, "lastError", "last_error"), cat
        samples = f"/tmp/samples-{engine}.jsonl"
        since = int(machine.succeed("date +%s"))
        call_json(f"{engine}-local", "Install", {"client_id": CLIENT, "accept_permissions": True,
                                                 "config_json": '{"read_only": true}'})
        as_wh(
            f"for i in $(seq 1 1200); do "
            f"whctl -p {engine}-local call ClientInstallService/ListInstalled | jq -c '.clients[0].state' >> {samples}; "
            f"grep -q -e containerId -e container_id <(tail -1 {samples}) && break; sleep 0.1; done"
        )
        rows = [json.loads(l) for l in machine.succeed(f"cat {samples}").splitlines() if l.strip() and l.strip() != "null"]
        pulls = [r.get("pull") for r in rows if r.get("pull")]
        machine.log(f"{engine}: {len(rows)} samples, {len(pulls)} with pull progress")
        for p in pulls:
            machine.log(f"{engine}: {json.dumps(p)}")
        assert get(rows[-1], "containerId", "container_id"), rows[-1]
        assert pulls, "no pull progress seen"
        total = int(get(pulls[-1], "bytesTotal", "bytes_total", default=0))
        assert total == layer_total, (total, layer_total)
        assert all(get(p, "totalKnown", "total_known") for p in pulls), pulls
        done = [int(get(p, "bytesDone", "bytes_done", default=0)) for p in pulls]
        assert done == sorted(done), f"bytes done went backwards: {done}"
        etas = [(d, int(get(p, "etaMs", "eta_ms", default=0))) for d, p in zip(done, pulls)]
        machine.log(f"{engine}: max bytes done {max(done)} of {total}; (done, eta) every 20th {etas[::20]}")
        # The throttled pull takes about two minutes; any ETA given must
        # be in that range, not hours.
        late = [e for d, e in etas if e]
        assert late, "no ETA"
        assert max(late) < 400_000, f"ETA too high: {max(late)} ms"

    with subtest(f"{version} pairs by itself on {engine}"):
        def connected(_):
            c = wh_clients(f"{engine}-local").get(CLIENT)
            machine.log(f"{engine}: client {c}")
            return bool(c and c.get("paired") and c.get("online")
                        and int(get(c, "lastSeen", "last_seen", default=0)) >= since)
        try:
            retry(connected, 60)
        except Exception:
            machine.log(core_log(engine)[-6000:])
            machine.log(logs(f"{engine}-local", CLIENT))
            raise
        machine.wait_until_succeeds(f"test ! -e {CLIENTS_DIR}/{CLIENT}/pair-token", timeout=60)
        assert core_log(engine).count("approved by install token") == 1
        assert not pairing_requests(f"{engine}-local")
        out = logs(f"{engine}-local", CLIENT)
        assert version in out, f"client log does not show version {version}"
        call(f"{engine}-local", "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_DELETE"})
        stop_core(engine)
