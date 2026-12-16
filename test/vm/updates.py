# Updates check: in-place client updates (CLIENT-STORE-PLAN section 10) on
# rootless podman and Docker. The stand-in client is the real Rako bridge
# behind a wrapper (see flake.nix) so it pairs and stays connected, as the
# health check needs; one image per version. Each scenario has its own
# client, installed at 0.1.0 while the catalogue offers nothing newer, then
# the catalogue is republished with the version under test.
# Runs with common.py prepended.

REPO = "localhost:5000/woodhouse/updclient"
VERSIONS = ["0.1.0", "0.1.1", "0.1.2", "0.1.3", "0.1.4", "0.1.5"]
CONFIG = '{"read_only": true}'
SOCKET_IN = {"podman": "default", "docker": "flag"}

AUTO = "woodhouse-upd-auto"      # auto update, dismiss, manual update, rollback
GROW = "woodhouse-upd-grow"      # a version adding a port
BAD = "woodhouse-upd-bad"        # a version that never connects
CRASH = "woodhouse-upd-crash"    # core restarts in the middle of a good update
CRASHBAD = "woodhouse-upd-crashbad"  # ... and of one that never connects
ALL = [AUTO, GROW, BAD, CRASH, CRASHBAD]
NETWORK = {AUTO: "outbound", GROW: "host", BAD: "outbound", CRASH: "outbound", CRASHBAD: "outbound"}
NEW_PORT = {"protocol": "udp", "port": 9770, "description": "Test replies"}

UPDATES = {
    "window-always-open": True,
    "check-interval": "5s",
    "health-connect-timeout": "30s",
    "health-stable-time": "15s",
}

boot_vm()

refs = {v: push_image(f"/etc/updclient-image-{v}", REPO, v) for v in VERSIONS}
rako_manifest = json.loads(machine.succeed("cat /etc/rako-client.json"))


def manifest(cid, version):
    m = json.loads(json.dumps(rako_manifest))
    m["id"] = cid
    m["name"] = f"Update test {cid}"
    perms = {"network": NETWORK[cid], "devices": []}
    if cid == GROW and version >= "0.1.2":
        perms["ports"] = [NEW_PORT]
    m["permissions"] = perms
    return m


def catalogue_of(offered):
    """offered: client id -> versions in the catalogue."""
    return [
        {"id": cid, "versions": [
            {"version": v, "image": refs[v], "published": "2026-01-01T00:00:00Z", "manifest": manifest(cid, v)}
            for v in offered.get(cid, ["0.1.0"])
        ]}
        for cid in ALL
    ]


publish_catalogue(catalogue_of({}))
findings = []


def finding(text):
    machine.log(f"FINDING: {text}")
    findings.append(text)


# ---- helpers ----

def now():
    return int(machine.succeed("date +%s"))


def offer(offered):
    republish_catalogue(catalogue_of(offered))


def camel(name):
    head, *rest = name.split("_")
    return head + "".join(w.capitalize() for w in rest)


def upd(engine, cid):
    """The client's update status, keys in camelCase (whctl prints the
    proto names)."""
    c = installed(engine, cid)
    assert c is not None, f"{cid} is not installed"
    return {camel(k): v for k, v in c.get("update", {}).items()}


def ustate(engine, cid):
    return upd(engine, cid).get("state", "UPDATE_STATE_NONE")


def version_of(engine, cid):
    return installed(engine, cid).get("version")


def wait_ustate(engine, cid, want, timeout=120):
    def ok(_):
        u = upd(engine, cid)
        machine.log(f"{engine}: {cid} update {u.get('state')} {u.get('phase', '')} version {version_of(engine, cid)}")
        return u.get("state") == want
    retry(ok, timeout)
    return upd(engine, cid)


def wait_updated(engine, cid, version, timeout=180):
    """The client runs `version` and no update or rollback is in progress."""
    def ok(_):
        c = installed(engine, cid)
        u = c.get("update", {})
        machine.log(f"{engine}: {cid} {c.get('version')} update {u.get('state')} {u.get('phase', '')}")
        return c.get("version") == version and u.get("state") != "UPDATE_STATE_UPDATING"
    retry(ok, timeout)
    return installed(engine, cid)


def wait_phase(engine, cid, phases, timeout=120):
    def ok(_):
        u = upd(engine, cid)
        machine.log(f"{engine}: {cid} update {u.get('state')} {u.get('phase', '')}")
        return u.get("state") == "UPDATE_STATE_UPDATING" and u.get("phase") in phases
    retry(ok, timeout)


def diagnose(engine, cid):
    machine.log("---- diagnostics ----")
    machine.log(core_log(engine)[-5000:])
    for f in (lambda: json.dumps(installed(engine, cid)), lambda: logs(engine, cid),
              lambda: in_client(engine, cid, "ls -ln /data")):
        try:
            machine.log(f())
        except Exception as e:
            machine.log(f"diagnostic failed: {e}")


def wait_online(engine, cid, since, timeout=90):
    """The client is paired and has connected at or after `since`."""
    def ok(_):
        c = wh_clients(engine).get(cid)
        machine.log(f"{engine}: {cid} {c}")
        return bool(c and c.get("paired") and c.get("online")
                    and int(get(c, "lastSeen", "last_seen", default=0)) >= since)
    try:
        retry(ok, timeout)
    except Exception:
        diagnose(engine, cid)
        raise


def running_id(engine, cid):
    status, container = state(engine, cid)
    assert status == "CONTAINER_STATUS_RUNNING", f"{cid} is {status}"
    return container


def in_client(engine, cid, cmd):
    return engine_cli(engine, f"exec {running_id(engine, cid)} sh -c {shlex.quote(cmd)}")


def data_of(engine, cid):
    """What /data holds, from inside the running client."""
    ls = set(in_client(engine, cid, "ls -1 /data").split())
    out = {
        "files": ls,
        "marker": in_client(engine, cid, "cat /data/marker").strip(),
        "boots": in_client(engine, cid, "cat /data/boots-log").split(),
        "owners": dict(
            reversed(line.split(" ", 1))
            for line in in_client(engine, cid, "stat -c '%u:%g %n' /data /data/marker /data/boots-log").strip().splitlines()
        ),
    }
    machine.log(f"{engine}: {cid} data {out}")
    return out


def check_owned(d):
    for path in ("/data", "/data/marker", "/data/boots-log"):
        assert d["owners"][path] == "65532:65532", d["owners"]


def snapshot_path(engine, cid):
    return f"{HOME}/core-{engine}/db/client-snapshots/{cid}.tar"


def install(engine, cid):
    t0 = now()
    machine.log(f"{engine}: installing {cid}")
    call(engine, "Install", {"client_id": cid, "version": "0.1.0", "config_json": CONFIG, "accept_permissions": True})
    machine.log(f"{engine}: install call returned after {now() - t0}s")
    wait_status(engine, cid, "CONTAINER_STATUS_RUNNING")
    wait_online(engine, cid, t0)
    machine.log(f"{engine}: {cid} online after {now() - t0}s")
    d = data_of(engine, cid)
    assert d["marker"] == "created-by-0.1.0" and d["boots"] == ["0.1.0"], d
    check_owned(d)


def uninstall(engine, cid):
    call(engine, "Uninstall", {"client_id": cid, "data": "DATA_ON_UNINSTALL_DELETE"})


def start(engine, **kw):
    start_core(engine, socket_in=SOCKET_IN[engine], updates=UPDATES, **kw)


def run_engine(engine):
    d = f"{HOME}/core-{engine}"
    offer({})
    with subtest(f"{engine}: core up, nothing to update"):
        start(engine)
        login(engine)
        st = call_json(engine, "GetEngineStatus")
        assert st.get("available") is True, st
        assert st.get("kind") == f"ENGINE_KIND_{engine.upper()}", st
        for cid in ALL:
            install(engine, cid)
            u = upd(engine, cid)
            assert u["state"] == "UPDATE_STATE_NONE", u
            assert not u.get("previousVersion") and not u.get("canRollback"), u
        assert upd(engine, AUTO).get("autoUpdate") is True, upd(engine, AUTO)

    # ---- The update window is core's own (there is no OS agent here) ----
    with subtest(f"{engine}: the update window is set and read back by core"):
        def window():
            return json.loads(as_wh(f"whctl -p {engine} call SystemService/GetUpdateWindow"))

        w = window()
        assert not w.get("configured"), w
        assert int(w["window"].get("start_minute", 0)) == 120 and int(w["window"]["end_minute"]) == 300, w
        # Over midnight, in a zone with daylight saving.
        req = shlex.quote(json.dumps({"window": {"start_minute": 1320, "end_minute": 90, "time_zone": "Europe/London"}}))
        as_wh(f"whctl -p {engine} call SystemService/SetUpdateWindow {req}")
        w = window()
        assert w.get("configured") is True, w
        assert int(w["window"]["start_minute"]) == 1320 and int(w["window"]["end_minute"]) == 90, w
        assert w["window"]["time_zone"] == "Europe/London", w
        assert int(w["next_open_ms"]) > 0, w
        # Too short is refused and changes nothing.
        bad = shlex.quote(json.dumps({"window": {"start_minute": 60, "end_minute": 90}}))
        status, out, err = as_wh_status(f"whctl -p {engine} call SystemService/SetUpdateWindow {bad}")
        assert status != 0 and "60 minutes" in err, (status, out, err)
        assert int(window()["window"]["start_minute"]) == 1320
        # No agent: the rest of the service is unavailable.
        status, out, err = as_wh_status(f"whctl -p {engine} call SystemService/GetUpdateStatus")
        assert status != 0, out

    # ---- 1. auto update, nothing new asked for ----
    with subtest(f"{engine}: auto update without growth"):
        before = running_id(engine, AUTO)
        t0 = now()
        offer({AUTO: ["0.1.0", "0.1.1"]})
        wait_updated(engine, AUTO, "0.1.1")
        u = upd(engine, AUTO)
        assert u["state"] == "UPDATE_STATE_NONE", u
        assert u.get("previousVersion") == "0.1.0", u
        assert int(u.get("snapshotAtMs", 0)) > t0 * 1000 - 1000, u
        assert u.get("canRollback") is True, u
        assert not u.get("lastError"), u
        assert running_id(engine, AUTO) != before
        wait_online(engine, AUTO, t0)
        dd = data_of(engine, AUTO)
        assert dd["marker"] == "created-by-0.1.0", dd
        assert dd["boots"] == ["0.1.0", "0.1.1"], dd
        check_owned(dd)
        assert "version=0.1.1" in logs(engine, AUTO)
        machine.succeed(f"test -s {snapshot_path(engine, AUTO)}")

    # ---- engine facts for the report ----
    with subtest(f"{engine}: engine facts (system/df, archive ownership)"):
        sock = ENGINES[engine][0]
        df = as_wh(f"curl -s --unix-socket {sock} 'http://localhost/system/df?type=volume'")
        vols = [v for v in (json.loads(df).get("Volumes") or []) if v["Name"].endswith(f"-{AUTO}-data")]
        finding(f"{engine}: /system/df?type=volume for the client's volume: {json.dumps(vols)}")
        snap_listing = machine.succeed(f"tar tvf {snapshot_path(engine, AUTO)}")
        finding(f"{engine}: snapshot tar listing (owner column): {snap_listing.strip()}")
        # The restore checks below assert that ownership comes back.

    # ---- 2. a version adding a port waits for approval ----
    with subtest(f"{engine}: a port added needs approval, nothing changes until then"):
        assert [r for r in call_json(engine, "GetFirewall").get("rules", []) if get(r, "clientId", "client_id") == GROW] == []
        before = running_id(engine, GROW)
        offer({AUTO: ["0.1.0", "0.1.1"], GROW: ["0.1.0", "0.1.2"]})
        u = wait_ustate(engine, GROW, "UPDATE_STATE_NEEDS_APPROVAL")
        assert u["availableVersion"] == "0.1.2", u
        assert any("9770" in x for x in u.get("permissionIncrease", [])), u
        assert u.get("approvalReasons"), u
        machine.sleep(15)  # Three checks; none may act.
        assert version_of(engine, GROW) == "0.1.0"
        assert running_id(engine, GROW) == before
        assert ustate(engine, GROW) == "UPDATE_STATE_NEEDS_APPROVAL"
        assert [r for r in call_json(engine, "GetFirewall").get("rules", []) if get(r, "clientId", "client_id") == GROW] == []
        err = call_fails(engine, "Update", {"client_id": GROW})
        assert "needs approval" in err, err
        assert version_of(engine, GROW) == "0.1.0"

        t0 = now()
        call(engine, "Update", {"client_id": GROW, "accept_permissions": True})
        wait_updated(engine, GROW, "0.1.2")
        assert ustate(engine, GROW) == "UPDATE_STATE_NONE", upd(engine, GROW)
        rules = [(get(r, "clientId", "client_id"), r["protocol"], r["port"]) for r in call_json(engine, "GetFirewall").get("rules", [])]
        assert (GROW, "udp", 9770) in rules, rules
        wait_online(engine, GROW, t0)
        dd = data_of(engine, GROW)
        assert dd["marker"] == "created-by-0.1.0" and dd["boots"] == ["0.1.0", "0.1.2"], dd
        assert upd(engine, GROW).get("previousVersion") == "0.1.0"

    # ---- 3. a version that never connects is rolled back ----
    with subtest(f"{engine}: health failure rolls back and restores /data"):
        t0 = now()
        offer({AUTO: ["0.1.0", "0.1.1"], GROW: ["0.1.0", "0.1.2"], BAD: ["0.1.0", "0.1.3"]})
        u = wait_ustate(engine, BAD, "UPDATE_STATE_ROLLED_BACK", timeout=240)
        assert version_of(engine, BAD) == "0.1.0"
        assert u.get("failedVersion") == "0.1.3", u
        assert "health check" in u.get("lastError", ""), u
        assert not u.get("previousVersion") and not u.get("canRollback"), u
        wait_online(engine, BAD, t0)
        dd = data_of(engine, BAD)
        assert dd["marker"] == "created-by-0.1.0", dd
        assert "bad-ran" not in dd["files"], f"data not restored: {dd}"
        assert dd["boots"] == ["0.1.0", "0.1.0"], dd  # Once before, once after the rollback.
        check_owned(dd)
        assert "version=0.1.0" in logs(engine, BAD)
        machine.succeed(f"test ! -e {snapshot_path(engine, BAD)}")
        err = call_fails(engine, "Rollback", {"client_id": BAD})
        assert "snapshot" in err, err
        # Not retried automatically.
        machine.sleep(20)
        assert version_of(engine, BAD) == "0.1.0"
        assert ustate(engine, BAD) == "UPDATE_STATE_ROLLED_BACK", upd(engine, BAD)
        assert core_log(engine).count(f"{BAD}: updating 0.1.0 to 0.1.3") == 1, core_log(engine)
        # A newer version is.
        t0 = now()
        offer({AUTO: ["0.1.0", "0.1.1"], GROW: ["0.1.0", "0.1.2"], BAD: ["0.1.0", "0.1.3", "0.1.4"]})
        wait_updated(engine, BAD, "0.1.4")
        assert ustate(engine, BAD) == "UPDATE_STATE_NONE", upd(engine, BAD)
        wait_online(engine, BAD, t0)

    # ---- 4. core restarts in the middle of an update ----
    with subtest(f"{engine}: core restart during a good update's health check"):
        offer({AUTO: ["0.1.0", "0.1.1"], GROW: ["0.1.0", "0.1.2"], BAD: ["0.1.0", "0.1.3", "0.1.4"],
               CRASH: ["0.1.0", "0.1.1"]})
        wait_phase(engine, CRASH, ["UPDATE_PHASE_STARTING", "UPDATE_PHASE_HEALTH_CHECK"])
        t0 = now()
        restart_core(engine, socket_in=SOCKET_IN[engine], updates=UPDATES)
        login(engine)
        wait_updated(engine, CRASH, "0.1.1", timeout=180)
        assert ustate(engine, CRASH) == "UPDATE_STATE_NONE", upd(engine, CRASH)
        assert upd(engine, CRASH).get("previousVersion") == "0.1.0"
        assert "resuming the update" in core_log(engine), core_log(engine)
        wait_online(engine, CRASH, t0)
        dd = data_of(engine, CRASH)
        assert dd["marker"] == "created-by-0.1.0" and dd["boots"][0] == "0.1.0" and dd["boots"][-1] == "0.1.1", dd
        check_owned(dd)

    with subtest(f"{engine}: core restart during a failing update's health check"):
        offer({AUTO: ["0.1.0", "0.1.1"], GROW: ["0.1.0", "0.1.2"], BAD: ["0.1.0", "0.1.3", "0.1.4"],
               CRASH: ["0.1.0", "0.1.1"], CRASHBAD: ["0.1.0", "0.1.3"]})
        wait_phase(engine, CRASHBAD, ["UPDATE_PHASE_STARTING", "UPDATE_PHASE_HEALTH_CHECK"])
        t0 = now()
        restart_core(engine, socket_in=SOCKET_IN[engine], updates=UPDATES)
        login(engine)
        u = wait_ustate(engine, CRASHBAD, "UPDATE_STATE_ROLLED_BACK", timeout=240)
        assert version_of(engine, CRASHBAD) == "0.1.0"
        assert u.get("failedVersion") == "0.1.3", u
        wait_online(engine, CRASHBAD, t0)
        dd = data_of(engine, CRASHBAD)
        assert dd["marker"] == "created-by-0.1.0" and "bad-ran" not in dd["files"], dd
        check_owned(dd)

    # ---- 5. dismiss ----
    base = ["0.1.0", "0.1.1"]
    with subtest(f"{engine}: dismiss hides a version, a newer one shows again"):
        call(engine, "SetAutoUpdate", {"client_id": AUTO, "enabled": False})
        assert not upd(engine, AUTO).get("autoUpdate"), upd(engine, AUTO)
        offer({AUTO: base + ["0.1.4"]})
        u = wait_ustate(engine, AUTO, "UPDATE_STATE_AVAILABLE")
        assert u["availableVersion"] == "0.1.4", u
        machine.sleep(12)
        assert version_of(engine, AUTO) == "0.1.1", "auto off, yet it updated"
        assert ustate(engine, AUTO) == "UPDATE_STATE_AVAILABLE"
        call(engine, "DismissUpdate", {"client_id": AUTO, "version": "0.1.4"})
        u = upd(engine, AUTO)
        assert u["state"] == "UPDATE_STATE_NONE" and u.get("dismissedVersion") == "0.1.4", u
        assert not u.get("availableVersion"), u
        machine.sleep(7)
        assert ustate(engine, AUTO) == "UPDATE_STATE_NONE"
        offer({AUTO: base + ["0.1.4", "0.1.5"]})
        u = wait_ustate(engine, AUTO, "UPDATE_STATE_AVAILABLE")
        assert u["availableVersion"] == "0.1.5", u
        # Dismissing survives a core restart.
        call(engine, "DismissUpdate", {"client_id": AUTO, "version": "0.1.5"})
        restart_core(engine, socket_in=SOCKET_IN[engine], updates=UPDATES)
        login(engine)
        u = upd(engine, AUTO)
        assert u["state"] == "UPDATE_STATE_NONE" and u.get("dismissedVersion") == "0.1.5", u
        # A dismissed version can still be installed by hand.
        assert version_of(engine, AUTO) == "0.1.1"

    # ---- 6. manual update, snapshot replaced, manual rollback ----
    with subtest(f"{engine}: manual update replaces the snapshot; rollback restores it"):
        snap = snapshot_path(engine, AUTO)
        first = machine.succeed(f"tar tf {snap}")
        assert "after-first-update" not in first, first
        in_client(engine, AUTO, "echo one > /data/after-first-update")
        t0 = now()
        call(engine, "Update", {"client_id": AUTO})
        wait_updated(engine, AUTO, "0.1.5")
        u = upd(engine, AUTO)
        assert u["state"] == "UPDATE_STATE_NONE" and u.get("previousVersion") == "0.1.1" and u.get("canRollback"), u
        second = machine.succeed(f"tar tf {snap}")
        assert "after-first-update" in second, f"snapshot not replaced: {second}"
        wait_online(engine, AUTO, t0)
        in_client(engine, AUTO, "echo two > /data/after-second-update")
        dd = data_of(engine, AUTO)
        assert dd["boots"] == ["0.1.0", "0.1.1", "0.1.5"], dd

        t0 = now()
        call(engine, "Rollback", {"client_id": AUTO})
        wait_updated(engine, AUTO, "0.1.1")
        u = upd(engine, AUTO)
        # 0.1.5 was dismissed above, so the rolled-back version is not offered.
        assert u["state"] == "UPDATE_STATE_NONE" and u.get("failedVersion") == "0.1.5", u
        assert not u.get("canRollback") and not u.get("previousVersion"), u
        wait_online(engine, AUTO, t0)
        dd = data_of(engine, AUTO)
        assert "after-first-update" in dd["files"], dd
        assert "after-second-update" not in dd["files"], f"data not restored: {dd}"
        assert dd["marker"] == "created-by-0.1.0", dd
        assert dd["boots"] == ["0.1.0", "0.1.1", "0.1.1"], dd
        check_owned(dd)
        assert in_client(engine, AUTO, "stat -c '%u:%g' /data/after-first-update").strip() == "65532:65532"
        assert "version=0.1.1" in logs(engine, AUTO)
        machine.succeed(f"test ! -e {snap}")
        assert f"{AUTO}: rolled back to 0.1.1" in core_log(engine), core_log(engine)

    with subtest(f"{engine}: cleanup"):
        for cid in ALL:
            uninstall(engine, cid)
        assert not [v for v in volumes(engine) if "upd" in v], volumes(engine)
    stop_core(engine)


run_engine("podman")
run_engine("docker")
machine.log("FINDINGS:\n" + "\n".join(findings))
