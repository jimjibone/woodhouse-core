# Webui stage: not a check that passes or fails on its own. It boots the VM,
# serves a test-signed catalogue and runs core on rootless podman, then waits
# while a browser elsewhere drives the webui through forwarded ports
# (guest 4080 -> host 127.0.0.1:14080). Runs with common.py prepended.
#
# Control: write a command into the driver's shared dir on the host
# ($XDG_RUNTIME_DIR/shared-xchg/cmd, /tmp/shared/cmd in the VM); the result
# goes to out in the same dir.
#   stop-engine | start-engine        podman and Docker off or on
#   core-log                          core's journal into core.log
#   core-stacks                       goroutine dump into core.log (stops core)
#   disable-installer | enable-installer   restart core with installer.enabled
#   os-managed | self-managed         restart core with or without a (fake)
#                                     woodhouse-agent that takes the client
#                                     firewall rules; the sets it received are
#                                     in fakeagent.log next to core.log
#   install-ports-old                 install the ports test client at 1.0.0
#                                     (the install the clash test client then
#                                     collides with)
#   install-update-fixtures           install the two update fixtures again
#                                     (they are installed at start)
#   stop                              end the stage
#
# Update fixtures (installed at start, at 0.1.0, running the real Rako bridge
# so they connect): UPD_AUTO is offered 0.1.1, which asks for nothing new,
# with automatic updates off so it stays "available"; UPD_APPROVAL is offered
# 0.1.2, which adds UDP port 9770, so it needs approval. Updating either
# works: the images exist (0.1.3 is a build that never connects, not offered).

# COMP has companions (helper containers) that its settings turn on: a helper,
# one that needs a serial device (/dev/ttyS1 exists) and one that keeps
# crashing. Its 0.1.1 adds one that always runs and needs a device.

CLIENT = "woodhouse-testclient"
NONET = "woodhouse-testclient-nonet"
RAKO = "woodhouse-rako"
UPD_AUTO = "woodhouse-testclient-update"
UPD_APPROVAL = "woodhouse-testclient-update-approval"
UPD_REPO = "localhost:5000/woodhouse/updclient"
UPD_CONFIG = '{"read_only": true}'
COMP = "woodhouse-testclient-companions"
PORTS = "woodhouse-testclient-ports"
CLASH = "woodhouse-testclient-clash"
AGENT_SOCKET = f"{RUNTIME}/fake-agent.sock"
REPO = "localhost:5000/woodhouse/testclient"
RAKO_REPO = "localhost:5000/woodhouse/woodhouse-rako"
STAGE_HOURS = 6

boot_vm()

image_ref = push_image("/etc/testclient-image", REPO, "1")
rako_ref = push_image("/etc/rako-image", RAKO_REPO, "0.1.1")

# Every keyword of the settings form subset appears at least once.
settings_schema = {
    "$schema": "https://json-schema.org/draft/2020-12/schema",
    "type": "object",
    "additionalProperties": False,
    "required": ["message"],
    "properties": {
        "message": {"type": "string", "title": "Message", "description": "Printed at start.",
                    "default": "hello", "minLength": 1, "maxLength": 40},
        "host": {"type": "string", "title": "Host", "format": "hostname"},
        "address": {"type": "string", "title": "Address", "format": "ipv4"},
        "address6": {"type": "string", "title": "IPv6 address", "format": "ipv6"},
        "url": {"type": "string", "title": "URL", "format": "uri"},
        "code": {"type": "string", "title": "Code", "pattern": "^[A-Z]{3}$"},
        "mode": {"type": "string", "title": "Mode", "enum": ["fast", "slow"], "default": "fast"},
        "count": {"type": "integer", "title": "Count", "minimum": 1, "maximum": 10, "default": 3},
        "ratio": {"type": "number", "title": "Ratio", "minimum": 0, "maximum": 1},
        "level": {"type": "integer", "title": "Level", "enum": [1, 2, 3]},
        "debug": {"type": "boolean", "title": "Debug", "default": False},
        "peers": {"type": "array", "title": "Peers", "uniqueItems": True, "minItems": 0, "maxItems": 4,
                  "items": {"type": "string", "title": "Peer address", "format": "ipv4"}, "default": []},
    },
}


def manifest(client_id, name, network, devices, schema, ports=None):
    perms = {"network": network, "devices": devices}
    if ports:
        perms["ports"] = ports
    return {
        "id": client_id,
        "name": name,
        "kind": "bridge",
        "description": f"{name} for the webui stage.",
        "core_api": ">=2.0 <3",
        "permissions": perms,
        "config_schema": schema,
        "companions": [],
        "discover": {"usb": [], "mdns": [], "ssdp": []},
    }


def entry(client_id, ref, version, m, *more):
    versions = [(version, m)] + list(more)
    return {
        "id": client_id,
        "versions": [{"version": v, "image": ref, "published": "2026-01-01T00:00:00Z", "manifest": mm} for v, mm in versions],
    }


rako_manifest = json.loads(machine.succeed("cat /etc/rako-client.json"))
upd_refs = {v: push_image(f"/etc/updclient-image-{v}", UPD_REPO, v) for v in ["0.1.0", "0.1.1", "0.1.2"]}


def upd_manifest(client_id, name, network, ports=None):
    m = json.loads(json.dumps(rako_manifest))
    m["id"], m["name"] = client_id, name
    m["permissions"] = {"network": network, "devices": []}
    if ports:
        m["permissions"]["ports"] = ports
    return m


def upd_entry(client_id, name, network, versions):
    """versions: (version, ports) in the order offered."""
    return {"id": client_id, "versions": [
        {"version": v, "image": upd_refs[v], "published": "2026-01-01T00:00:00Z",
         "manifest": upd_manifest(client_id, name, network, ports)}
        for v, ports in versions
    ]}


comp_refs = {v: push_image(f"/etc/compclient-image-{v}", "localhost:5000/woodhouse/compclient", v)
             for v in ["0.1.0", "0.1.1"]}
helper_ref = push_image("/etc/helper-image-1", "localhost:5000/woodhouse/helper", "1")
crash_ref = push_image("/etc/helper-image-3", "localhost:5000/woodhouse/helper", "3")


def comp_entry():
    """A client with companions turned on by its settings. 0.1.1 adds one that
    always runs and needs a device, so that update needs approval."""
    def comp(cid, image, name="", devices=(), key="", network="none"):
        out = {"id": cid, "image": image, "permissions": {"network": network, "devices": list(devices)},
               "config_schema": {}, "env": {"CLIENT_URL": "http://{{.Client.Host}}:1883/index.html"}}
        if name:
            out["web_ui"] = name
        if key:
            out["enabled_when"] = {"key": key, "equals": "install"}
        return out

    def option(title, default="none"):
        return {"type": "string", "title": title, "enum": ["none", "install"], "default": default}

    serial = {"kind": "serial", "description": "Test port"}
    companions = [
        comp("helper", helper_ref, "Test helper", key="helper", network="outbound"),
        comp("port", helper_ref, devices=[serial], key="port"),
        comp("crasher", crash_ref, key="crasher"),
    ]
    schema = {"type": "object", "additionalProperties": False, "properties": {
        "helper": option("Helper"), "port": option("Port helper"), "crasher": option("Crashing helper"),
    }}

    def version(v, companions):
        return {"version": v, "image": comp_refs[v], "published": "2026-01-01T00:00:00Z", "manifest": {
            **manifest(COMP, "Test client with companions", "outbound", [], schema),
            "core_api": ">=2.1 <3", "companions": companions,
        }}
    return {"id": COMP, "versions": [
        version("0.1.0", companions),
        version("0.1.1", companions + [comp("recorder", helper_ref, "Test recorder", devices=[serial])]),
    ]}


publish_catalogue([
    entry(CLIENT, image_ref, "1.0.0", manifest(
        CLIENT, "Test client", "outbound",
        [{"kind": "serial", "description": "Test serial port"}], settings_schema)),
    entry(NONET, image_ref, "1.0.0", manifest(
        NONET, "Test client without network", "none", [],
        {"type": "object", "properties": {}})),
    entry(RAKO, rako_ref, "0.1.1", rako_manifest),
    # The catalogue refuses two clients declaring the same port, counting each
    # by its newest version: PORTS 1.1.0 dropped its ports, so CLASH may
    # declare the same ones, and the installed 1.0.0 (install-ports-old) still
    # holds them.
    entry(PORTS, image_ref, "1.0.0", manifest(
        PORTS, "Test client with ports", "host", [], {"type": "object", "properties": {}},
        [{"protocol": "udp", "port": 9762, "description": "Test replies"},
         {"protocol": "tcp", "port": 8123, "description": "Test callbacks"}]),
        ("1.1.0", manifest(PORTS, "Test client with ports", "host", [], {"type": "object", "properties": {}}))),
    entry(CLASH, image_ref, "1.0.0", manifest(
        CLASH, "Test client clashing on a port", "host", [], {"type": "object", "properties": {}},
        [{"protocol": "udp", "port": 9762, "description": "Other replies"}])),
    comp_entry(),
    upd_entry(UPD_AUTO, "Test client with an update", "outbound", [("0.1.0", None), ("0.1.1", None)]),
    upd_entry(UPD_APPROVAL, "Test client with an update needing approval", "host", [
        ("0.1.0", None),
        ("0.1.2", [{"protocol": "udp", "port": 9770, "description": "Test replies"}]),
    ]),
])

# A stand-in for woodhouse-agent: takes the client firewall rules.
machine.succeed(
    f"systemd-run --collect --unit=fakeagent --uid={UID} --gid={UID} "
    f"fakeagent --socket {AGENT_SOCKET} --log /tmp/fakeagent.log"
)
machine.wait_until_succeeds(f"test -S {AGENT_SOCKET}")

start_core("podman", socket_in="default")
login("podman")


def install_update_fixtures():
    """The two update fixtures, at 0.1.0 (the catalogue offers newer ones).
    Automatic updates are switched off, so the first stays "available"."""
    have = {c.get("clientId", c.get("client_id")) for c in call_json("podman", "ListInstalled").get("clients", [])}
    for cid in (UPD_AUTO, UPD_APPROVAL):
        if cid in have:
            continue
        call("podman", "Install", {"client_id": cid, "version": "0.1.0", "config_json": UPD_CONFIG,
                                   "accept_permissions": True})
        call("podman", "SetAutoUpdate", {"client_id": cid, "enabled": False})


install_update_fixtures()
machine.log("stage ready: webui on host 127.0.0.1:14080, user admin")

def set_installer(enabled, agent=False):
    d = f"{HOME}/core-podman"
    # Core rewrites its config file as YAML, so it is built again here, as
    # start_core builds it (podman found at its default socket).
    cfg = {
        "server": {"api-addr": ":4000", "web-addr": ":4080"},
        "history": {"enabled": False},
        "installer": {
            "enabled": enabled,
            "channel": "test",
            "catalogue-url": "http://127.0.0.1:8088/channels/{channel}/index.json",
            "trusted-keys": ["/srv/cat/keys/catalogue.pub"],
            "reconcile-interval": "5s",
        },
    }
    stop_core("podman")
    machine.succeed("systemctl reset-failed core-podman || true")
    as_wh(f"echo {shlex.quote(json.dumps(cfg))} > {d}/woodhouse.json")
    machine.succeed(
        f"systemd-run --collect --unit=core-podman --uid={UID} --gid={UID} "
        f"-p WorkingDirectory={d} -E XDG_RUNTIME_DIR={RUNTIME} -E HOME={HOME} "
        f"woodhouse-core --config {d}/woodhouse.json --config-dir {d}/db"
        + (f" --agent-socket {AGENT_SOCKET}" if agent else "")
    )
    machine.wait_for_open_port(4000, timeout=60)
    machine.wait_for_open_port(4080, timeout=60)


machine.succeed("mkdir -p /tmp/shared && rm -f /tmp/shared/cmd")
deadline = STAGE_HOURS * 3600
waited = 0
while waited < deadline:
    # The driver runs commands with set -e, so the missing file must not
    # fail the command.
    _status, cmd = machine.execute("if [ -e /tmp/shared/cmd ]; then cat /tmp/shared/cmd; rm -f /tmp/shared/cmd; fi")
    cmd = cmd.strip()
    if not cmd:
        machine.sleep(2)
        waited += 2
        continue
    machine.log(f"stage command: {cmd}")
    if cmd == "stop":
        break
    elif cmd == "stop-engine":
        # Docker too: core would fall back to its socket.
        out = user_systemctl(f"stop {PODMAN_UNITS}")
        out += machine.succeed("systemctl stop docker.socket docker.service 2>&1 || true")
    elif cmd == "start-engine":
        out = user_systemctl("start podman.socket")
        out += machine.succeed("systemctl start docker.socket 2>&1 || true")
    elif cmd == "core-log":
        machine.succeed("journalctl -u core-podman --no-pager -o short-precise > /tmp/shared/core.log")
        out = "core.log written"
    elif cmd == "core-stacks":
        # SIGQUIT makes Go print every goroutine and exit.
        machine.succeed("systemctl kill -s QUIT core-podman")
        machine.sleep(3)
        machine.succeed("journalctl -u core-podman --no-pager -o cat > /tmp/shared/core.log")
        out = "stacks in core.log; core is stopped"
    elif cmd == "disable-installer":
        set_installer(False)
        out = "installer disabled"
    elif cmd == "enable-installer":
        set_installer(True)
        out = "installer enabled"
    elif cmd == "os-managed":
        set_installer(True, agent=True)
        out = "core restarted with the fake agent"
    elif cmd == "self-managed":
        set_installer(True)
        out = "core restarted without an agent"
    elif cmd == "install-ports-old":
        out = call("podman", "Install", {"client_id": PORTS, "version": "1.0.0", "accept_permissions": True})
    elif cmd == "install-update-fixtures":
        install_update_fixtures()
        out = "update fixtures installed"
    elif cmd == "agent-log":
        machine.succeed("cp /tmp/fakeagent.log /tmp/shared/fakeagent.log")
        out = "fakeagent.log written"
    else:
        out = f"unknown command {cmd!r}"
    machine.succeed(f"echo {shlex.quote(out)} > /tmp/shared/out")
