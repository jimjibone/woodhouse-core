# Pairing check: the real Rako bridge, in a container installed by core,
# pairs itself with the install token over its client socket, with no user
# step and no internet. Runs with common.py prepended.

CLIENT = "woodhouse-rako"
REPO = "localhost:5000/woodhouse/woodhouse-rako"
CLIENT_DIR = f"{CLIENTS_DIR}/{CLIENT}"
APPROVED = "approved by install token"
CONFIG = '{"read_only": true}'
# Where each engine's core finds its socket: podman's default, Docker by flag.
SOCKET_IN = {"podman": "default", "docker": "flag"}

boot_vm()

image_ref = push_image("/etc/rako-image", REPO, "0.1.1")
manifest = json.loads(machine.succeed("cat /etc/rako-client.json"))
publish_catalogue([
    {
        "id": CLIENT,
        "versions": [
            {
                "version": "0.1.1",
                "image": image_ref,
                "published": "2026-01-01T00:00:00Z",
                "manifest": manifest,
            }
        ],
    }
])


def now():
    return int(machine.succeed("date +%s"))


def approved(engine):
    return core_log(engine).count(APPROVED)


def diagnose(engine):
    """Print what is known about the client; for failed waits."""
    machine.log("---- diagnostics ----")
    machine.log(core_log(engine)[-6000:])
    try:
        machine.log(json.dumps(installed(engine, CLIENT)))
        machine.log(logs(engine, CLIENT))
    except Exception as e:
        machine.log(f"no client logs: {e}")
    try:
        machine.log(json.dumps(wh_clients(engine)))
    except Exception as e:
        machine.log(f"no client list: {e}")


def wait_connected(engine, since, timeout=60):
    """The client is paired and online, and has connected since `since`
    (seconds since the epoch). A client that exited fails at once."""
    def ok(_):
        status, _cid = state(engine, CLIENT)
        assert status != "CONTAINER_STATUS_EXITED" and status != "CONTAINER_STATUS_ERROR", \
            f"client container is {status}"
        c = wh_clients(engine).get(CLIENT)
        machine.log(f"{engine}: container {status}, client {c}")
        return bool(c and c.get("paired") and c.get("online")
                    and int(get(c, "lastSeen", "last_seen", default=0)) >= since)
    try:
        retry(ok, timeout)
    except Exception:
        diagnose(engine)
        raise


def wait_token_gone(engine):
    # Reconcile deletes the token file once the client is paired.
    machine.wait_until_succeeds(f"test ! -e {CLIENT_DIR}/pair-token", timeout=60)


def install(engine, **extra):
    req = {"client_id": CLIENT, "config_json": CONFIG, "accept_permissions": True}
    req.update(extra)
    call(engine, "Install", req)


def container_names(engine):
    return engine_cli(engine, "ps -a --format '{{.Names}}'")


def install_and_pair(engine):
    """Install, wait until it has paired by itself, check the aftermath.
    Returns the container id."""
    t0 = now()
    before = approved(engine)
    with subtest(f"{engine}: install"):
        install(engine)
        cid = wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING")
        machine.succeed(f"test -S {CLIENT_DIR}/core.sock")

    with subtest(f"{engine}: pairs by itself and connects"):
        wait_connected(engine, t0)
        wait_token_gone(engine)
        assert approved(engine) == before + 1, core_log(engine)
        assert pairing_requests(engine) == [], "a pairing request was shown"
        # Rako finds no bridge here, but must stay up.
        assert state(engine, CLIENT)[0] == "CONTAINER_STATUS_RUNNING"
        machine.log(logs(engine, CLIENT))

    with subtest(f"{engine}: rako's UDP 9761 is listed as a firewall rule"):
        fw = call_json(engine, "GetFirewall")
        assert fw.get("mode") == "FIREWALL_MODE_MANUAL", fw
        assert [(get(r, "clientId", "client_id"), r["protocol"], r["port"]) for r in fw.get("rules", [])] == [(CLIENT, "udp", 9761)], fw
        assert fw["rules"][0]["description"] == "Replies from Rako bridges", fw
    return cid


def run_engine(engine, full):
    with subtest(f"{engine}: core up and logged in"):
        start_core(engine, socket_in=SOCKET_IN[engine])
        login(engine)
        st = call_json(engine, "GetEngineStatus")
        assert st.get("available") is True, st
        assert st.get("kind") == f"ENGINE_KIND_{engine.upper()}", st

    cid = install_and_pair(engine)
    n_approved = approved(engine)

    if full:
        with subtest(f"{engine}: container restart reconnects without a token"):
            started = inspect(engine, cid)["State"]["StartedAt"]
            t0 = now()
            assert engine_api(engine, "POST", f"/containers/{cid}/restart") == 204
            retry(lambda _: inspect(engine, cid)["State"]["StartedAt"] != started, 60)
            wait_connected(engine, t0)
            assert state(engine, CLIENT)[1] == cid
            assert approved(engine) == n_approved, core_log(engine)
            machine.succeed(f"test ! -e {CLIENT_DIR}/pair-token")
            assert pairing_requests(engine) == []

        with subtest(f"{engine}: core restart reconnects through the new socket"):
            t0 = now()
            restart_core(engine, socket_in=SOCKET_IN[engine])
            machine.succeed(f"test -S {CLIENT_DIR}/core.sock")
            wait_connected(engine, t0)
            assert state(engine, CLIENT)[1] == cid
            assert approved(engine) == n_approved, core_log(engine)
            machine.succeed(f"test ! -e {CLIENT_DIR}/pair-token")
            assert pairing_requests(engine) == []

        if SOCKET_IN[engine] == "default":
            with subtest(f"{engine}: stays on its engine while that engine is down"):
                # Docker still answers at its default socket; core must not
                # recreate the client there.
                sock = ENGINES[engine][0]
                user_systemctl(f"stop {PODMAN_UNITS}")
                restart_core(engine, socket_in=SOCKET_IN[engine])
                st = call_json(engine, "GetEngineStatus")
                assert not st.get("available"), st
                assert sock in st.get("error", "") and "will not move" in st["error"], st
                machine.sleep(12)  # Two reconcile intervals.
                assert CLIENT not in container_names("docker"), container_names("docker")
                user_systemctl("start podman.socket")
                retry(lambda _: call_json(engine, "GetEngineStatus").get("available") is True, 60)
                st = call_json(engine, "GetEngineStatus")
                assert st.get("kind") == f"ENGINE_KIND_{engine.upper()}", st
                wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING")
                assert state(engine, CLIENT)[1] == cid
                assert CLIENT not in container_names("docker"), container_names("docker")

        with subtest(f"{engine}: uninstall keeping data, then reinstall"):
            call(engine, "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_KEEP"})
            assert installed(engine, CLIENT) is None
            assert CLIENT not in container_names(engine), container_names(engine)
            assert any(v.endswith(f"-{CLIENT}-data") for v in volumes(engine)), volumes(engine)
            machine.succeed(f"test ! -e {CLIENT_DIR}")
            assert not call_json(engine, "GetFirewall").get("rules"), "firewall rules left after uninstall"
            c = wh_clients(engine).get(CLIENT)
            assert c and c.get("paired"), f"client record lost: {c}"
            retry(lambda _: not wh_clients(engine)[CLIENT].get("online"), 30)

            t0 = now()
            install(engine)
            wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING")
            wait_connected(engine, t0)
            assert approved(engine) == n_approved, "reinstall paired again with a token"
            machine.succeed(f"test ! -e {CLIENT_DIR}/pair-token")
            assert pairing_requests(engine) == []
            assert len(call_json(engine, "GetFirewall").get("rules", [])) == 1, "rule not back after reinstall"

    with subtest(f"{engine}: uninstall deleting data"):
        call(engine, "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_DELETE"})
        assert installed(engine, CLIENT) is None
        assert CLIENT not in container_names(engine), container_names(engine)
        assert not any(v.endswith(f"-{CLIENT}-data") for v in volumes(engine)), volumes(engine)
        assert CLIENT not in wh_clients(engine), "client record still present"
        machine.succeed(f"test ! -e {CLIENT_DIR}")
        assert not call_json(engine, "GetFirewall").get("rules"), "firewall rules left after uninstall"

    stop_core(engine)


run_engine("podman", full=True)
run_engine("docker", full=False)
