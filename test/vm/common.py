import json
import shlex

# Shared helpers. The flake prepends this file to each test script, so the
# scripts use these names directly (and the driver's `machine`, `retry`, ...).

PASSWORD = "correct-horse-battery-staple"
UID = 900
RUNTIME = f"/run/user/{UID}"
HOME = "/var/lib/woodhouse"
CLIENTS_DIR = f"{RUNTIME}/woodhouse/clients"

ENGINES = {
    # name: (engine socket, api port, web port)
    "podman": (f"{RUNTIME}/podman/podman.sock", 4000, 4080),
    "docker": ("/run/docker.sock", 4100, 4180),
}


def as_wh(cmd):
    """Run cmd as the woodhouse user; return stdout, raise on failure."""
    status, out, err = as_wh_status(cmd)
    if status != 0:
        raise Exception(f"command failed ({status}): {cmd}\nstdout: {out}\nstderr: {err}")
    return out


def as_wh_status(cmd):
    """Run cmd as the woodhouse user; return (status, stdout, stderr)."""
    env = f"XDG_RUNTIME_DIR={RUNTIME} HOME={HOME}"
    full = f"cd {HOME} && runuser -u woodhouse -- env {env} bash -c {shlex.quote(cmd)} 2>/tmp/as_wh.err"
    status, out = machine.execute(full)
    err = machine.succeed("cat /tmp/as_wh.err || true")
    return status, out, err


def engine_cli(engine, cmd):
    if engine == "podman":
        return as_wh(f"podman {cmd}")
    return machine.succeed(f"docker {cmd}")


def engine_api(engine, method, path):
    """Call the engine's REST API over its socket; return the HTTP status."""
    sock = ENGINES[engine][0]
    out = as_wh(f"curl -s -o /dev/null -w '%{{http_code}}' --unix-socket {sock} -X {method} http://localhost{path}")
    return int(out.strip())


def inspect(engine, cid):
    return json.loads(engine_cli(engine, f"inspect {cid}"))[0]


def volumes(engine):
    return engine_cli(engine, "volume ls --format '{{.Name}}'").split()


def get(d, *names, default=None):
    """The first of the given keys present in d (protojson uses camelCase)."""
    for n in names:
        if n in d:
            return d[n]
    return default


def parse_json_stream(text):
    """Decode concatenated JSON values (whctl prints one per message)."""
    dec = json.JSONDecoder()
    out, i = [], 0
    while True:
        while i < len(text) and text[i].isspace():
            i += 1
        if i >= len(text):
            return out
        v, i = dec.raw_decode(text, i)
        out.append(v)


# ---- core's gRPC API through whctl (profile = engine name) ----

def call(engine, method, req=None):
    data = "" if req is None else shlex.quote(json.dumps(req))
    return as_wh(f"whctl -p {engine} call ClientInstallService/{method} {data}")


def call_json(engine, method, req=None):
    return json.loads(call(engine, method, req))


def call_fails(engine, method, req=None):
    """Call a method that must fail; return whctl's stderr."""
    data = "" if req is None else shlex.quote(json.dumps(req))
    status, out, err = as_wh_status(f"whctl -p {engine} call ClientInstallService/{method} {data}")
    assert status != 0, f"{method} unexpectedly succeeded: {out}"
    return err


def installed(engine, client):
    for c in call_json(engine, "ListInstalled").get("clients", []):
        if get(c, "clientId", "client_id") == client:
            return c
    return None


def state(engine, client):
    c = installed(engine, client)
    if c is None:
        return None, None
    st = c.get("state", {})
    return get(st, "status"), get(st, "containerId", "container_id")


def wait_status(engine, client, want, timeout=180):
    def ok(_):
        status, _cid = state(engine, client)
        machine.log(f"{engine}: {client} status {status}")
        return status == want
    retry(ok, timeout)
    return state(engine, client)[1]


def logs(engine, client, tail=200):
    out = call(engine, "StreamLogs", {"client_id": client, "tail": tail})
    lines = [m.get("line", "") for m in parse_json_stream(out)]
    return "\n".join(lines) + "\n"


def wh_clients(engine):
    """Woodhouse clients as core's UserService knows them, by id."""
    out = as_wh(f"whctl -p {engine} clients --defaults")
    return {c["id"]: c for c in parse_json_stream(out)}


def pairing_requests(engine):
    return parse_json_stream(as_wh(f"whctl -p {engine} pairings"))


# ---- host side ----

def push_image(archive, repo, tag):
    """Copy a docker-archive to the local registry; return repo@digest."""
    machine.succeed(
        f"skopeo copy --quiet --policy /etc/installer-test/policy.json --dest-tls-verify=false "
        f"docker-archive:{archive} docker://{repo}:{tag}"
    )
    digest = machine.succeed(
        f"skopeo inspect --tls-verify=false --format '{{{{.Digest}}}}' docker://{repo}:{tag}"
    ).strip()
    ref = f"{repo}@{digest}"
    machine.log(f"pushed {ref}")
    return ref


def publish_catalogue(clients, channel="test"):
    """Sign a catalogue with a throwaway key and serve it on 127.0.0.1:8088.
    clients: the index's "clients" list."""
    index = {
        "schema": 1,
        "channel": channel,
        "serial": 0,
        "issued": "2026-01-01T00:00:00Z",
        "expires": "2026-01-02T00:00:00Z",
        "clients": clients,
        "revoked": [],
    }
    machine.succeed(f"mkdir -p /srv/cat/channels/{channel} /srv/cat/keys")
    machine.succeed(f"echo {shlex.quote(json.dumps(index))} > /srv/cat/channels/{channel}/index.json")
    machine.succeed("whcatalogue keygen -dir /srv/cat/keys")
    machine.succeed(f"whcatalogue sign -repo /srv/cat -channel {channel} -key /srv/cat/keys/catalogue.key")
    machine.succeed(f"whcatalogue verify -pub /srv/cat/keys/catalogue.pub /srv/cat/channels/{channel}/index.json")
    machine.succeed("chmod -R a+rX /srv/cat")
    machine.succeed("systemd-run --collect --unit=catalogue-http -p WorkingDirectory=/srv/cat python3 -m http.server 8088 --bind 127.0.0.1")
    machine.wait_until_succeeds(f"curl -sf http://127.0.0.1:8088/channels/{channel}/index.json.sig >/dev/null")


def republish_catalogue(clients, channel="test"):
    """Replace the clients of the served catalogue and sign it again (the
    serial goes up, as core insists)."""
    path = f"/srv/cat/channels/{channel}/index.json"
    index = json.loads(machine.succeed(f"cat {path}"))
    index["clients"] = clients
    machine.succeed(f"echo {shlex.quote(json.dumps(index))} > {path}")
    machine.succeed(f"whcatalogue sign -repo /srv/cat -channel {channel} -key /srv/cat/keys/catalogue.key")
    machine.succeed(f"whcatalogue verify -pub /srv/cat/keys/catalogue.pub {path}")
    machine.succeed("chmod -R a+rX /srv/cat")


def start_core(engine, socket_in="config", channel="test", agent_socket=None, updates=None):
    """Run core as uid 900 in unit core-<engine>, logged in as admin.
    socket_in: "config" (container-socket in the config file), "flag"
    (--container-socket) or "default" (podman's default socket).
    agent_socket: with one, core hands its client firewall rules to the
    agent there (as on woodhouse-os); without, it only lists them.
    updates: the installer.updates settings; with them the catalogue is also
    refreshed every 5s, so a republished one is seen quickly."""
    sock, api, web = ENGINES[engine]
    d = f"{HOME}/core-{engine}"
    installer = {
        "channel": channel,
        "catalogue-url": "http://127.0.0.1:8088/channels/{channel}/index.json",
        "trusted-keys": ["/srv/cat/keys/catalogue.pub"],
        "reconcile-interval": "5s",
    }
    flag = ""
    if socket_in == "config":
        installer["container-socket"] = sock
    elif socket_in == "flag":
        flag = f"--container-socket {sock}"
    if updates:
        installer["updates"] = updates
        installer["refresh-interval"] = "5s"
    if agent_socket:
        flag += f" --agent-socket {agent_socket}"
    cfg = {
        "server": {"api-addr": f":{api}", "web-addr": f":{web}"},
        "history": {"enabled": False},
        "installer": installer,
    }
    as_wh(f"mkdir -p {d}/db && echo {shlex.quote(json.dumps(cfg))} > {d}/woodhouse.json")
    # YAML is a superset of JSON.
    machine.succeed(
        f"systemd-run --collect --unit=core-{engine} --uid={UID} --gid={UID} "
        f"-p WorkingDirectory={d} -E XDG_RUNTIME_DIR={RUNTIME} -E HOME={HOME} "
        f"woodhouse-core --config {d}/woodhouse.json --config-dir {d}/db {flag}"
    )
    machine.wait_for_open_port(api, timeout=60)


def login(engine):
    _sock, api, _web = ENGINES[engine]
    as_wh(f"echo {PASSWORD} | whctl -p {engine} login -s localhost:{api} -u admin --password-stdin -y")


def stop_core(engine):
    machine.succeed(f"systemctl stop core-{engine}")
    machine.wait_until_fails(f"systemctl is-active core-{engine}")


def restart_core(engine, **kw):
    stop_core(engine)
    machine.succeed(f"systemctl reset-failed core-{engine} || true")
    start_core(engine, **kw)


# The units serving podman's socket for the woodhouse user.
PODMAN_UNITS = "podman.socket podman.service"


def user_systemctl(args):
    return machine.succeed(f"systemctl --user -M woodhouse@ {args} 2>&1 || true")


def core_log(engine):
    return machine.succeed(f"journalctl -u core-{engine} --no-pager -o cat")


def boot_vm():
    start_all()
    machine.wait_for_unit("multi-user.target")
    machine.wait_for_unit("docker-registry.service")
    machine.wait_for_unit("docker.service")
    machine.wait_until_succeeds(
        f"test -S {ENGINES['podman'][0]} || systemctl --user -M woodhouse@ start podman.socket", timeout=60)
    machine.wait_until_succeeds(f"test -S {ENGINES['podman'][0]}", timeout=60)
