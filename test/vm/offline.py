# Offline check: core installs a stand-in client through rootless podman and
# rootful Docker from a locally served, test-signed catalogue. Runs with
# common.py prepended.

CLIENT = "woodhouse-testclient"
NONET = "woodhouse-testclient-nonet"
PORTS_A = "woodhouse-testclient-porta"
PORTS_B = "woodhouse-testclient-portb"
REPO = "localhost:5000/woodhouse/testclient"
CLIENT_DIR = f"{CLIENTS_DIR}/{CLIENT}"

boot_vm()

# Publish the test client image to the local registry and get its digest.
image_ref = push_image("/etc/testclient-image", REPO, "1")
digest = image_ref.split("@")[1]


def manifest(client_id, network, devices, ports=None):
    perms = {"network": network, "devices": devices}
    if ports:
        perms["ports"] = ports
    return {
        "id": client_id,
        "name": "Test client",
        "kind": "bridge",
        "description": "Stand-in client for the installer VM test.",
        "core_api": ">=2.0 <3",
        "permissions": perms,
        "config_schema": {
            "type": "object",
            "additionalProperties": False,
            "properties": {"message": {"type": "string", "default": "hello"}},
        },
        "companions": [],
        "discover": {"usb": [], "mdns": [], "ssdp": []},
    }


def version_of(client_id, version, network, devices, ports=None):
    return {
        "version": version,
        "image": image_ref,
        "published": "2026-01-01T00:00:00Z",
        "manifest": manifest(client_id, network, devices, ports),
    }


def entry(client_id, network, devices):
    return {"id": client_id, "versions": [version_of(client_id, "1.0.0", network, devices)]}


# The catalogue refuses two clients declaring the same port, counting each
# client by its newest version. A's newest version no longer declares its
# ports, so B may take them; A 1.0.0, still installable by version, holds
# them. That is the stale-catalogue clash core refuses at install time.
A_PORTS = [
    {"protocol": "udp", "port": 9761, "description": "Test replies"},
    {"protocol": "tcp", "port": 9762, "description": "Test callbacks"},
]
B_PORTS = [{"protocol": "udp", "port": 9761, "description": "Other replies"}]


publish_catalogue([
    entry(CLIENT, "outbound", [{"kind": "serial", "description": "Test serial port"}]),
    entry(NONET, "none", []),
    {"id": PORTS_A, "versions": [
        version_of(PORTS_A, "1.0.0", "host", [], A_PORTS),
        version_of(PORTS_A, "1.1.0", "host", []),
    ]},
    {"id": PORTS_B, "versions": [version_of(PORTS_B, "1.0.0", "host", [], B_PORTS)]},
])


def firewall(engine):
    fw = call_json(engine, "GetFirewall")
    machine.log(json.dumps(fw))
    return fw, sorted((get(r, "clientId", "client_id"), r["protocol"], r["port"]) for r in fw.get("rules", []))



def wait_ready(engine, client=CLIENT):
    def ok(_):
        return "ready" in logs(engine, client)
    retry(ok, 60)
    return logs(engine, client)


def run_engine(engine):
    sock, api, _web = ENGINES[engine]
    with subtest(f"{engine}: core up and logged in"):
        start_core(engine)
        login(engine)

    with subtest(f"{engine}: engine status"):
        st = call_json(engine, "GetEngineStatus")
        machine.log(json.dumps(st))
        assert st.get("available") is True, st
        assert st.get("kind") == f"ENGINE_KIND_{engine.upper()}", st
        if engine == "podman":
            assert st.get("rootless") is True, st
            assert not st.get("warnings"), st
        else:
            assert not st.get("rootless"), st
            assert st.get("warnings"), "rootful docker must warn"

    with subtest(f"{engine}: catalogue"):
        cat = call_json(engine, "GetCatalogue", {"refresh": True})
        machine.log(json.dumps(cat))
        assert cat.get("channel") == "test", cat
        assert not get(cat, "lastError", "last_error"), cat
        by_id = {c["id"]: c for c in cat["clients"]}
        assert set(by_id) == {CLIENT, NONET, PORTS_A, PORTS_B}, by_id.keys()
        a_old = [v for v in by_id[PORTS_A]["versions"] if v["version"] == "1.0.0"][0]
        assert [(p["protocol"], p["port"]) for p in a_old["permissions"]["ports"]] == [("udp", 9761), ("tcp", 9762)], a_old
        assert a_old["permissions"]["ports"][0]["description"] == "Test replies", a_old
        v = by_id[CLIENT]["versions"][0]
        assert v["image"] == image_ref, v
        assert v.get("compatible") is True, v

    with subtest(f"{engine}: install refused without accepting permissions"):
        call_fails(engine, "Install", {"client_id": CLIENT, "device_paths": ["/dev/ttyS1"]})

    with subtest(f"{engine}: install refused with bad config"):
        call_fails(engine, "Install", {"client_id": CLIENT, "config_json": '{"nope": 1}',
                                       "device_paths": ["/dev/ttyS1"], "accept_permissions": True})

    with subtest(f"{engine}: install"):
        call(engine, "Install", {"client_id": CLIENT, "config_json": '{"message":"one"}',
                                 "device_paths": ["/dev/ttyS1"], "accept_permissions": True})
        cid = wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING")
        out = wait_ready(engine)
        machine.log(out)
        assert "boots=1" in out, out
        assert "args=--store /data" in out, out
        assert f"id={CLIENT}" in out, out
        assert "addr=unix:///run/woodhouse/core.sock" in out, out
        assert "pairfile=/run/woodhouse/pair-token" in out, out
        assert "token_prefix=whpt_" in out, out
        assert "sock=present" in out, out
        assert "runmount=ro" in out, out
        assert '"message":"one"' in out, out
        assert "uid=65532 gid=65532" in out, out
        assert "CapEff:\t0000000000000000" in out, out
        assert "NoNewPrivs:\t1" in out, out
        assert "rootfs=ro" in out, out
        assert "serial=ok" in out, out

    with subtest(f"{engine}: container settings"):
        ins = inspect(engine, cid)
        hc = ins["HostConfig"]
        labels = ins["Config"]["Labels"]
        machine.log(json.dumps({"HostConfig": hc, "Labels": labels, "Mounts": ins["Mounts"], "Env": ins["Config"]["Env"]}))
        assert ins["Config"]["Image"] == image_ref or ins["Image"].endswith(digest.split(":")[1]) or image_ref in ins["Config"]["Image"], ins["Config"]["Image"]
        assert hc["ReadonlyRootfs"] is True
        assert hc["RestartPolicy"]["Name"] == "unless-stopped", hc["RestartPolicy"]
        assert hc["Memory"] > 0 and hc["PidsLimit"] > 0
        assert hc["LogConfig"]["Type"] == ("k8s-file" if engine == "podman" else "json-file"), hc["LogConfig"]
        assert labels.get("io.woodhouse.installer.client") == CLIENT, labels
        assert labels.get("io.woodhouse.installer.role") == "client", labels
        # Core is reached over the socket dir, read-only; no host gateway.
        runmounts = [m for m in ins["Mounts"] if m["Destination"] == "/run/woodhouse"]
        assert len(runmounts) == 1, ins["Mounts"]
        assert runmounts[0]["Type"] == "bind", runmounts
        assert runmounts[0]["Source"] == CLIENT_DIR, runmounts
        assert runmounts[0]["RW"] is False, runmounts
        env = ins["Config"]["Env"]
        assert "WOODHOUSE_CORE_ADDR=unix:///run/woodhouse/core.sock" in env, env
        assert "WOODHOUSE_PAIR_TOKEN_FILE=/run/woodhouse/pair-token" in env, env
        assert f"WOODHOUSE_CLIENT_ID={CLIENT}" in env, env
        assert hc.get("NetworkMode") != "none", hc.get("NetworkMode")
        extra = " ".join(hc.get("ExtraHosts") or [])
        assert "host-gateway" not in extra and "host.docker.internal" not in extra and "host.containers.internal" not in extra, extra

    with subtest(f"{engine}: runtime dir while installed"):
        machine.succeed(f"test -S {CLIENT_DIR}/core.sock")
        token = machine.succeed(f"cat {CLIENT_DIR}/pair-token").strip()
        assert token.startswith("whpt_"), "pair token has the wrong form"
        # The test client never pairs, so the token stays.
        assert token == machine.succeed(f"cat {CLIENT_DIR}/pair-token").strip()

    with subtest(f"{engine}: network none client"):
        call(engine, "Install", {"client_id": NONET, "accept_permissions": True})
        nid = wait_status(engine, NONET, "CONTAINER_STATUS_RUNNING")
        out = wait_ready(engine, NONET)
        assert "sock=present" in out and "token_prefix=whpt_" in out, out
        hc = inspect(engine, nid)["HostConfig"]
        assert hc["NetworkMode"] == "none", hc["NetworkMode"]
        call(engine, "Uninstall", {"client_id": NONET, "data": "DATA_ON_UNINSTALL_DELETE"})
        assert installed(engine, NONET) is None
        machine.succeed(f"test ! -e {CLIENTS_DIR}/{NONET}")

    with subtest(f"{engine}: firewall ports: rules listed, clash refused, rules go with the client"):
        fw, rules = firewall(engine)
        # No agent here, so core only reports the rules (self-managed core).
        assert fw.get("mode") == "FIREWALL_MODE_MANUAL", fw
        assert rules == [], rules
        call(engine, "Install", {"client_id": PORTS_A, "version": "1.0.0", "accept_permissions": True})
        wait_status(engine, PORTS_A, "CONTAINER_STATUS_RUNNING")
        fw, rules = firewall(engine)
        assert rules == [(PORTS_A, "tcp", 9762), (PORTS_A, "udp", 9761)], rules
        assert {r["description"] for r in fw["rules"]} == {"Test replies", "Test callbacks"}, fw
        err = call_fails(engine, "Install", {"client_id": PORTS_B, "accept_permissions": True})
        assert PORTS_A in err and "UDP port 9761" in err, err
        assert "failedprecondition" in err.lower().replace(" ", ""), err
        assert installed(engine, PORTS_B) is None
        # A stopped client keeps its rules.
        call(engine, "StopClient", {"client_id": PORTS_A})
        wait_status(engine, PORTS_A, "CONTAINER_STATUS_EXITED")
        assert firewall(engine)[1] == [(PORTS_A, "tcp", 9762), (PORTS_A, "udp", 9761)]
        # They survive a core restart.
        restart_core(engine)
        assert firewall(engine)[1] == [(PORTS_A, "tcp", 9762), (PORTS_A, "udp", 9761)]
        # Uninstalling, keeping the data, frees them: B can have the port.
        call(engine, "Uninstall", {"client_id": PORTS_A, "data": "DATA_ON_UNINSTALL_KEEP"})
        assert firewall(engine)[1] == []
        call(engine, "Install", {"client_id": PORTS_B, "accept_permissions": True})
        wait_status(engine, PORTS_B, "CONTAINER_STATUS_RUNNING")
        assert firewall(engine)[1] == [(PORTS_B, "udp", 9761)]
        call(engine, "Uninstall", {"client_id": PORTS_B, "data": "DATA_ON_UNINSTALL_DELETE"})
        assert firewall(engine)[1] == []
        # A reinstall (picking up the kept data) brings A's rules back; deleting
        # its data removes them again.
        call(engine, "Install", {"client_id": PORTS_A, "version": "1.0.0", "accept_permissions": True})
        assert firewall(engine)[1] == [(PORTS_A, "tcp", 9762), (PORTS_A, "udp", 9761)]
        call(engine, "Uninstall", {"client_id": PORTS_A, "data": "DATA_ON_UNINSTALL_DELETE"})
        assert firewall(engine)[1] == []

    with subtest(f"{engine}: unlabelled container is left alone"):
        engine_cli(engine, f"run -d --name bystander-{engine} {image_ref}")

    with subtest(f"{engine}: core restart adopts the container"):
        restart_core(engine)
        assert wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING") == cid
        machine.succeed(f"test -S {CLIENT_DIR}/core.sock")

    with subtest(f"{engine}: configure recreates and keeps data"):
        call(engine, "ConfigureClient", {"client_id": CLIENT, "config_json": '{"message":"two"}',
                                         "device_paths": ["/dev/ttyS1"]})

        def recreated(_):
            status, new = state(engine, CLIENT)
            return status == "CONTAINER_STATUS_RUNNING" and new and new != cid
        retry(recreated, 120)
        cid2 = state(engine, CLIENT)[1]
        out = wait_ready(engine)
        assert '"message":"two"' in out and "boots=2" in out, out
        machine.succeed(f"test -S {CLIENT_DIR}/core.sock")

    with subtest(f"{engine}: stop and start"):
        call(engine, "StopClient", {"client_id": CLIENT})
        wait_status(engine, CLIENT, "CONTAINER_STATUS_EXITED")
        restart_core(engine)
        status, _ = state(engine, CLIENT)
        assert status == "CONTAINER_STATUS_EXITED", f"stopped client restarted by reconcile: {status}"
        call(engine, "StartClient", {"client_id": CLIENT})
        assert wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING") == cid2

    with subtest(f"{engine}: container removed behind core's back is recreated"):
        engine_cli(engine, f"rm -f {cid2}")

        def back(_):
            status, new = state(engine, CLIENT)
            return status == "CONTAINER_STATUS_RUNNING" and new and new != cid2
        retry(back, 60)
        out = wait_ready(engine)
        assert "boots=" in out and "boots=1\n" not in out, out

    with subtest(f"{engine}: uninstall needs a data choice"):
        err = call_fails(engine, "Uninstall", {"client_id": CLIENT})
        assert "invalidargument" in err.lower().replace(" ", ""), err
        err = call_fails(engine, "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_UNSPECIFIED"})
        assert "invalidargument" in err.lower().replace(" ", ""), err
        assert installed(engine, CLIENT) is not None
        assert any(v.endswith(f"-{CLIENT}-data") for v in volumes(engine)), volumes(engine)

    with subtest(f"{engine}: uninstall keeping data, reinstall"):
        call(engine, "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_KEEP"})
        assert installed(engine, CLIENT) is None
        assert any(v.endswith(f"-{CLIENT}-data") for v in volumes(engine)), volumes(engine)
        machine.succeed(f"test ! -e {CLIENT_DIR}")
        call(engine, "Install", {"client_id": CLIENT, "device_paths": ["/dev/ttyS1"], "accept_permissions": True})
        wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING")
        out = wait_ready(engine)
        assert "boots=1\n" not in out, f"data volume not reused: {out}"
        machine.succeed(f"test -S {CLIENT_DIR}/core.sock")

    with subtest(f"{engine}: uninstall removing data"):
        call(engine, "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_DELETE"})
        assert installed(engine, CLIENT) is None
        assert not any(v.endswith(f"-{CLIENT}-data") for v in volumes(engine)), volumes(engine)
        machine.succeed(f"test ! -e {CLIENT_DIR}")
        out = engine_cli(engine, "ps -a --format '{{.Names}}'")
        assert f"bystander-{engine}" in out, out
        assert CLIENT not in out, out
        engine_cli(engine, f"rm -f bystander-{engine}")

    stop_core(engine)


run_engine("podman")
run_engine("docker")
