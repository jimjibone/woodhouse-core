# Companions check: a client with a helper container (CLIENT-STORE-PLAN
# section 9.3), on one engine: ENGINE is set by the flake, so the two engines
# run side by side. The client is the real Rako bridge behind a wrapper that
# also serves a page on port 1883; the helper fetches that page over the
# private network. The helper is off by default and turned on by the client's
# config.
# Runs with common.py prepended.

CID = "woodhouse-comp"
CLIENT_REPO = "localhost:5000/woodhouse/compclient"
HELPER_REPO = "localhost:5000/woodhouse/helper"
LABEL = "io.woodhouse.installer."
HELPER_RUNTIME = f"{RUNTIME}/woodhouse/companions/{CID}/helper"
DEFAULT_NET = {"podman": "podman", "docker": "bridge"}[ENGINE]
UPDATES = {
    "window-always-open": True,
    "check-interval": "5s",
    "health-connect-timeout": "40s",
    "health-stable-time": "10s",
}
SCHEMA = {
    "type": "object",
    "additionalProperties": False,
    "properties": {
        "helper": {"type": "string", "enum": ["no", "yes"], "default": "no"},
        "port": {"type": "string", "enum": ["no", "yes"], "default": "no"},
        "greeting": {"type": "string", "default": "hello"},
    },
}

boot_vm()
# Version 3 of the helper writes to /data, then exits: it goes with 0.1.2.
HELPER_FOR = {"0.1.0": "1", "0.1.1": "2", "0.1.2": "3"}
clients = {v: push_image(f"/etc/compclient-image-{v}", CLIENT_REPO, v) for v in HELPER_FOR}
helpers = {v: push_image(f"/etc/helper-image-{v}", HELPER_REPO, v) for v in HELPER_FOR.values()}


def manifest(version):
    return {
        "id": CID, "name": "Companion test", "kind": "bridge", "description": "Test", "core_api": ">=2.1 <3",
        "permissions": {"network": "outbound", "devices": []},
        "config_schema": SCHEMA,
        "companions": [{
            "id": "helper",
            "image": helpers[HELPER_FOR[version]],
            "permissions": {"network": "none", "devices": []},
            "config_schema": {},
            "enabled_when": {"key": "helper", "equals": "yes"},
            "env": {
                "CLIENT_URL": "http://{{.Client.Host}}:1883/index.html",
                "GREETING": "{{.Config.greeting}}",
                "SOCKET": "{{.Web.Socket}}",
                "BASE": "{{.Web.BaseURL}}",
            },
            "web_ui": "Helper",
        }, {
            # The same helper with a serial port, for the device checks.
            "id": "port",
            "image": helpers["1"],
            "permissions": {"network": "none", "devices": [{"kind": "serial", "description": "Test port"}]},
            "config_schema": {},
            "enabled_when": {"key": "port", "equals": "yes"},
            "env": {
                "CLIENT_URL": "http://{{.Client.Host}}:1883/index.html",
                "PORT": "{{.Devices.serial}}",
            },
        }],
        "discover": {"usb": [], "mdns": [], "ssdp": []},
    }


def catalogue_of(versions):
    return [{"id": CID, "versions": [
        {"version": v, "image": clients[v], "published": "2026-01-01T00:00:00Z", "manifest": manifest(v)}
        for v in versions
    ]}]


# ---- helpers ----

def ids(role):
    return engine_cli(ENGINE, f"ps -a --no-trunc --filter label={LABEL}role={role} --format '{{{{.ID}}}}'").split()


def one(role):
    found = ids(role)
    assert len(found) == 1, f"{role}: {found}"
    return inspect(ENGINE, found[0])


def running(role):
    found = ids(role)
    return len(found) == 1 and inspect(ENGINE, found[0])["State"]["Running"]


def container_logs(role):
    return engine_cli(ENGINE, f"logs {ids(role)[0]} 2>&1")


def in_container(role, cmd):
    return engine_cli(ENGINE, f"exec {ids(role)[0]} sh -c {shlex.quote(cmd)}")


def networks():
    return [n for n in engine_cli(ENGINE, "network ls --format '{{.Name}}'").split() if n.startswith("wh-")]


def data_volumes():
    return sorted(v for v in volumes(ENGINE) if CID in v)


def until(what, f, timeout=90):
    def ok(_):
        try:
            return f()
        except Exception as e:
            machine.log(f"waiting for {what}: {e}")
            return False
    try:
        retry(ok, timeout)
    except Exception:
        diagnose(what)
        raise


def diagnose(what):
    machine.log(f"---- timed out waiting for {what} ----")
    machine.log(core_log(ENGINE)[-6000:])
    for f in (lambda: json.dumps(installed(ENGINE, CID)), lambda: engine_cli(ENGINE, "ps -a"),
              lambda: container_logs("client")[-3000:], lambda: container_logs("companion")[-3000:]):
        try:
            machine.log(f())
        except Exception as e:
            machine.log(f"diagnostic failed: {e}")


def online():
    c = wh_clients(ENGINE).get(CID)
    return bool(c and c.get("paired") and c.get("online"))


def helper_ok():
    """The helper runs and has fetched the client's page since it started."""
    return running("companion") and "client=page-from-client" in container_logs("companion").rsplit("helper version=", 1)[-1]


def all_up():
    return running("client") and online() and helper_ok()


def configure(helper, **kw):
    call(ENGINE, "ConfigureClient", {"client_id": CID, "config_json": json.dumps({"helper": helper, **kw}),
                                     "accept_permissions": True})


def companion(cid):
    """The companion as the API reports it, and its container's state."""
    c = next(c for c in installed(ENGINE, CID)["companions"] if c["companion"]["id"] == cid)
    return c, c.get("state", {})


def install(helper, version):
    call(ENGINE, "Install", {"client_id": CID, "version": version, "accept_permissions": True,
                             "config_json": json.dumps({"helper": helper})})


def helper_boots():
    return in_container("companion", "cat /data/boots").split()


def helper_data_ok():
    out = in_container("companion", "stat -c '%u:%g %a' /data; ls /data; cat /data/marker")
    machine.log(f"helper data: {out}")
    assert out.splitlines()[0] == "65532:65532 700", out
    assert "bad-ran" not in out, out
    assert "created-by-1" in out, out


def wait_version(version, state="UPDATE_STATE_NONE"):
    def ok():
        c = installed(ENGINE, CID)
        u = c.get("update", {})
        machine.log(f"{c.get('version')} {u}")
        return c.get("version") == version and u.get("state", "UPDATE_STATE_NONE") == state
    until(f"version {version} {state}", ok, 240)


def snapshots():
    out = machine.succeed(f"ls {HOME}/core-{ENGINE}/db/client-snapshots 2>/dev/null || true")
    return sorted(out.split())


# ---- the check ----

publish_catalogue(catalogue_of(["0.1.0"]))
start_core(ENGINE, updates=UPDATES)
login(ENGINE)

with subtest("companion off: only the client, no private network"):
    install("no", "0.1.0")
    until("client online", lambda: running("client") and online())
    assert ids("companion") == [] and networks() == [], (ids("companion"), networks())
    assert len(data_volumes()) == 1, data_volumes()

with subtest("turning a companion on needs approval"):
    c, st = companion("helper")
    assert not c.get("enabled") and not st, c
    err = call_fails(ENGINE, "ConfigureClient", {"client_id": CID, "config_json": json.dumps({"helper": "yes"})})
    assert "helper" in err, err
    assert json.loads(installed(ENGINE, CID)["config_json"]) == {"helper": "no"}, installed(ENGINE, CID)
    machine.sleep(7)
    assert ids("companion") == [], ids("companion")

with subtest("companion on: network, container, env, sandbox"):
    configure("yes", greeting="good day")
    until("client and helper up", all_up)
    nets = networks()
    assert len(nets) == 1, nets
    net = json.loads(engine_cli(ENGINE, f"network inspect {nets[0]}"))[0]
    assert get(net, "Internal", "internal") is True, net
    client, helper = one("client"), one("companion")
    cn, hn = client["NetworkSettings"]["Networks"], helper["NetworkSettings"]["Networks"]
    assert set(cn) == {DEFAULT_NET, nets[0]}, cn
    assert CID in cn[nets[0]]["Aliases"], cn
    assert set(hn) == {nets[0]}, hn
    hc = helper["HostConfig"]
    assert hc["ReadonlyRootfs"] is True and hc["Memory"] == 256 << 20 and hc["PidsLimit"] == 128, hc
    assert helper["Config"]["User"] == "65532:65532", helper["Config"]
    env = helper["Config"]["Env"]
    assert "GREETING=good day" in env and f"CLIENT_URL=http://{CID}:1883/index.html" in env, env
    assert "SOCKET=/run/companion/web.sock" in env and f"BASE=/companions/{CID}/helper" in env, env
    assert not [e for e in env if e.startswith("WOODHOUSE_")], env
    mounts = {m["Destination"] for m in helper["Mounts"]}
    assert mounts - {"/tmp"} == {"/data", "/run/companion"}, mounts
    log = container_logs("companion")
    assert "uid=65532" in log and "rootfs=ro" in log and "rundir=rw" in log, log
    # Core's user can reach and remove what the helper leaves in its dir.
    as_wh(f"test -e {HELPER_RUNTIME}/probe && rm -f {HELPER_RUNTIME}/probe")
    helper_data_ok()
    assert len(data_volumes()) == 2, data_volumes()

with subtest("the API reports the companion and streams its logs"):
    c, st = companion("helper")
    assert c.get("enabled") and st["status"] == "CONTAINER_STATUS_RUNNING", c
    assert st["container_id"] == ids("companion")[0], (st, ids("companion"))
    out = call(ENGINE, "StreamLogs", {"client_id": CID, "companion_id": "helper", "tail": 200})
    lines = [m.get("line", "") for m in parse_json_stream(out)]
    assert "client=page-from-client" in lines, lines
    assert not [line for line in lines if "compclient" in line], lines
    assert "compclient version=0.1.0" in logs(ENGINE, CID)

with subtest("a core restart adopts both"):
    before = ids("client") + ids("companion")
    restart_core(ENGINE, updates=UPDATES)
    login(ENGINE)
    until("client online again", online)
    machine.sleep(12)  # Two reconciles.
    assert ids("client") + ids("companion") == before, (before, ids("client"), ids("companion"))

with subtest("stop, start and restart cover the companion"):
    call(ENGINE, "StopClient", {"client_id": CID})
    assert not running("client") and not running("companion")
    machine.sleep(7)
    assert not running("client") and not running("companion"), "reconcile started it again"
    call(ENGINE, "StartClient", {"client_id": CID})
    until("both up after start", all_up)
    boots = len(helper_boots())
    call(ENGINE, "RestartClient", {"client_id": CID})
    until("helper restarted", lambda: all_up() and len(helper_boots()) == boots + 1)

with subtest("an update moves both to their new images and snapshots both"):
    republish_catalogue(catalogue_of(["0.1.0", "0.1.1"]))
    wait_version("0.1.1")
    until("both up on the new version", all_up)
    assert "helper version=2" in container_logs("companion"), container_logs("companion")
    helper_data_ok()
    assert snapshots() == [f"{CID}--helper.tar", f"{CID}.tar"], snapshots()

with subtest("an update whose companion does not run is rolled back with its data"):
    in_container("companion", "echo keep > /data/before-bad")
    republish_catalogue(catalogue_of(["0.1.0", "0.1.1", "0.1.2"]))
    wait_version("0.1.1", "UPDATE_STATE_ROLLED_BACK")
    until("both up after the rollback", all_up)
    machine.log(f"rolled back because: {installed(ENGINE, CID)['update'].get('last_error')}")
    assert "helper" in installed(ENGINE, CID)["update"].get("last_error", ""), installed(ENGINE, CID)
    assert "helper version=2" in container_logs("companion")
    helper_data_ok()
    assert in_container("companion", "cat /data/before-bad").strip() == "keep"
    in_container("companion", "echo x > /data/still-writable")
    assert snapshots() == [], snapshots()

with subtest("turning the companion off keeps its data"):
    boots = helper_boots()
    configure("no")
    until("helper and network gone", lambda: ids("companion") == [] and networks() == [] and running("client") and online())
    assert set(one("client")["NetworkSettings"]["Networks"]) == {DEFAULT_NET}
    assert len(data_volumes()) == 2, data_volumes()
    machine.succeed(f"test ! -e {HELPER_RUNTIME}")
    configure("yes")
    until("both up again", all_up)
    assert helper_boots()[: len(boots)] == boots, (boots, helper_boots())
    helper_data_ok()

with subtest("a removed network is made again"):
    stop_core(ENGINE)  # Else it makes the containers again in between.
    for c in ids("companion") + ids("client"):
        engine_cli(ENGINE, f"rm -f {c}")
    engine_cli(ENGINE, f"network rm {networks()[0]}")
    start_core(ENGINE, updates=UPDATES)
    login(ENGINE)
    until("both up on a new network", lambda: len(networks()) == 1 and all_up())

with subtest("a reboot brings both back"):
    boots = len(helper_boots())
    stop_core(ENGINE)
    machine.shutdown()
    machine.start()
    boot_vm()
    machine.succeed("systemd-run --collect --unit=catalogue-http -p WorkingDirectory=/srv/cat python3 -m http.server 8088 --bind 127.0.0.1")
    start_core(ENGINE, updates=UPDATES)
    login(ENGINE)
    until("both up after the reboot", all_up)
    assert len(helper_boots()) > boots
    helper_data_ok()

with subtest("uninstall keeping data, then reinstall"):
    boots = helper_boots()
    call(ENGINE, "Uninstall", {"client_id": CID, "data": "DATA_ON_UNINSTALL_KEEP"})
    assert ids("client") + ids("companion") + networks() == [], (ids("client"), ids("companion"), networks())
    assert len(data_volumes()) == 2, data_volumes()
    # A new install forgets which versions failed, so the bad one goes first.
    republish_catalogue(catalogue_of(["0.1.0", "0.1.1"]))
    machine.sleep(7)  # Core fetches every 5s.
    install("yes", "0.1.1")
    until("both up after the reinstall", all_up)
    assert helper_boots()[: len(boots)] == boots, (boots, helper_boots())

with subtest("a companion with a device, given as a link"):
    link = "/dev/test-port"
    machine.succeed(f"ln -sfn /dev/ttyS1 {link}")
    want = {"client_id": CID, "config_json": json.dumps({"helper": "no", "port": "yes"}), "accept_permissions": True}
    err = call_fails(ENGINE, "ConfigureClient", want)
    assert "needs a path" in err, err
    call(ENGINE, "ConfigureClient", {**want, "companion_devices": [{"companion_id": "port", "device_paths": [link]}]})

    def port_up():
        _, st = companion("port")
        return st.get("status") == "CONTAINER_STATUS_RUNNING" and running("companion") and online()
    until("the companion with a device", port_up)
    # The link is kept, the container gets what it points at.
    assert companion("port")[0]["device_paths"] == [link], companion("port")
    port = one("companion")
    assert "PORT=/dev/ttyS1" in port["Config"]["Env"], port["Config"]["Env"]
    in_container("companion", "echo x > /dev/ttyS1")
    # A companion left out of a change keeps its paths.
    call(ENGINE, "ConfigureClient", {**want, "config_json": json.dumps({"helper": "no", "port": "yes", "greeting": "hi"})})
    assert companion("port")[0]["device_paths"] == [link], companion("port")

    # An unplugged device: the companion reports it, the client stays up.
    machine.succeed(f"rm {link}")
    until("the missing device reported", lambda: link in companion("port")[1].get("error", ""))
    assert running("client") and online(), installed(ENGINE, CID)
    # Other settings can still be changed.
    call(ENGINE, "ConfigureClient", {**want, "companion_devices": [{"companion_id": "port", "device_paths": [link]}]})
    machine.succeed(f"ln -sfn /dev/ttyS1 {link}")
    until("the device back", lambda: port_up() and not companion("port")[1].get("error"))

with subtest("uninstall deleting data leaves nothing"):
    call(ENGINE, "Uninstall", {"client_id": CID, "data": "DATA_ON_UNINSTALL_DELETE"})
    left = ids("client") + ids("companion") + networks() + data_volumes()
    assert left == [], left
    machine.succeed(f"test ! -e {RUNTIME}/woodhouse/companions/{CID}")

stop_core(ENGINE)
