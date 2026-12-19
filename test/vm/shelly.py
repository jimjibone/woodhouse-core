# Shelly check: the real Shelly bridge, first run by hand (as on a host that
# predates the client store), then taken over by an install from the store,
# against fake Shelly Plus devices found by mDNS (fake-shelly.py) on their own
# network. avahi runs on the host as on woodhouse-os, so this also checks the
# bridge's mDNS browsing and avahi work side by side. Runs with common.py
# prepended.

CLIENT = "woodhouse-shelly"
OLD_ID = "shelly"  # the id a bridge run by hand has
REPO = "localhost:5000/woodhouse/woodhouse-shelly"
VERSION = "0.1.0"
SOCKET_IN = {"podman": "default", "docker": "flag"}

PLUG = "192.0.2.20"   # stays on
LAMP = "192.0.2.21"   # switched off during the takeover
MACS = {PLUG: "020000000020", LAMP: "020000000021"}


def dev_id(ip):
    return "shelly" + MACS[ip].lower()


def mdns_host(ip):
    return f"ShellyPlusPlugUK-{MACS[ip]}"


def start_devices():
    machine.succeed(
        "ip netns add shl",
        "ip link add shl0 type veth peer name eth0 netns shl",
        "ip addr add 192.0.2.1/24 dev shl0",
        "ip link set shl0 up",
        "ip -n shl link set lo up",
        f"ip -n shl addr add {PLUG}/24 dev eth0",
        f"ip -n shl addr add {LAMP}/24 dev eth0",
        "ip -n shl link set eth0 up",
        "ip -n shl route add 224.0.0.0/4 dev eth0",
        "systemd-run --collect --unit=fake-shelly -p NetworkNamespacePath=/run/netns/shl "
        f"$(command -v python3) /etc/fake-shelly.py {shlex.quote(json.dumps(MACS))}",
    )
    for ip in MACS:
        machine.wait_until_succeeds(f"curl -sf -m 2 http://{ip}/shelly", timeout=30)


def set_lamp(on):
    machine.succeed(f"ip -n shl addr {'add' if on else 'del'} {LAMP}/24 dev eth0")


def real_power(ip):
    req = json.dumps({"id": 1, "src": "test", "method": "Shelly.GetStatus"})
    out = machine.succeed(f"curl -sf -m 2 -d {shlex.quote(req)} http://{ip}/rpc")
    return json.loads(out)["result"]["switch:0"]["output"]


def avahi_sees_devices():
    """avahi on the host still browses and resolves the devices. With -t
    avahi-browse can exit before the first answers arrive: callers retry."""
    out = machine.succeed("timeout 15 avahi-browse -rpt _http._tcp || true")
    machine.log(out)
    return all(mdns_host(ip) in out and ip in out for ip in (PLUG,))


def avahi_ok():
    machine.succeed("systemctl is-active avahi-daemon.service")
    machine.succeed("avahi-resolve -4 -n machine.local")
    try:
        retry(lambda _: avahi_sees_devices(), 30)
    except Exception:
        for c in ["journalctl -u fake-shelly --no-pager -o cat | tail -40",
                  "journalctl -u avahi-daemon --no-pager | tail -40",
                  "timeout 10 avahi-browse -arp || true", "ss -ulpn | grep 5353"]:
            machine.log(f"{c}\n" + machine.execute(c + " 2>&1")[1])
        raise AssertionError("avahi no longer sees the devices")


def devices(engine):
    return {d["id"]: d for d in parse_json_stream(as_wh(f"whctl -p {engine} devices --defaults"))}


def online(dev):
    """The root endpoint's online attribute, wherever the JSON nests it."""
    def find(v, inside):
        if isinstance(v, dict):
            if inside and v.get("id") == "online" and "value" in v:
                return json.dumps(v["value"])
            for x in v.values():
                r = find(x, inside or v.get("id") == "online")
                if r is not None:
                    return r
        elif isinstance(v, list):
            for x in v:
                r = find(x, inside)
                if r is not None:
                    return r
        return None
    r = find(dev, False)
    return None if r is None else "true" in r


def wait_devices(engine, want, timeout=90):
    """want: ip -> whether it must be online."""
    def ok(_):
        devs = devices(engine)
        got = {ip: online(devs[dev_id(ip)]) if dev_id(ip) in devs else None for ip in want}
        machine.log(f"{engine}: devices {got}")
        return got == want
    try:
        retry(ok, timeout)
    except Exception:
        machine.log(json.dumps(devices(engine)))
        machine.log(core_log(engine)[-4000:])
        raise


def user(engine, method, req):
    return as_wh(f"whctl -p {engine} call UserService/{method} {shlex.quote(json.dumps(req))}")


def switch(engine, ip, on):
    as_wh(f"whctl -p {engine} action {dev_id(ip)} 1 on_off --set on={'true' if on else 'false'}")
    assert real_power(ip) == on, real_power(ip)


def start_by_hand(engine):
    api = ENGINES[engine][1]
    store = f"{HOME}/shelly-{engine}"
    machine.succeed(f"install -d -o woodhouse -g woodhouse {store}")
    machine.succeed(
        f"systemd-run --unit=shelly-{engine} --uid={UID} --gid={UID} "
        f"woodhouse-shelly --store {store} --addr localhost:{api}")


def stop_by_hand(engine):
    machine.succeed(f"systemctl stop shelly-{engine}; systemctl reset-failed shelly-{engine} || true")


def hand_log(engine):
    return machine.succeed(f"journalctl -u shelly-{engine} --no-pager -o cat")


def user_data(engine):
    """What the user attached to the devices: zones, labels, favourites."""
    zones = parse_json_stream(as_wh(f"whctl -p {engine} zones"))
    favs = parse_json_stream(as_wh(f"whctl -p {engine} favorites"))
    labels = {ip: "Bench lamp" in json.dumps(devices(engine).get(dev_id(ip), {})) for ip in (PLUG, LAMP)}
    zones = sorted(json.dumps(z, sort_keys=True) for z in zones)
    # Only which services are favourites: the rest is live state.
    favs = sorted(f["device_service"]["key"] for f in favs if "device_service" in f)
    return {"zones": zones, "favourites": favs, "labels": labels}


def wait_client(engine, cid, want_online, timeout=60):
    retry(lambda _: bool(wh_clients(engine).get(cid, {}).get("online")) == want_online, timeout)


boot_vm()
machine.wait_for_unit("avahi-daemon.service")
start_devices()
with subtest("avahi sees the fake devices before any bridge runs"):
    retry(lambda _: avahi_sees_devices(), 60)

image_ref = push_image("/etc/shelly-image", REPO, VERSION)
publish_catalogue([{"id": CLIENT, "versions": [{
    "version": VERSION,
    "image": image_ref,
    "published": "2026-01-01T00:00:00Z",
    "manifest": json.loads(machine.succeed("cat /etc/shelly-client.json")),
}]}])


def run_engine(engine):
    with subtest(f"{engine}: core up"):
        start_core(engine, socket_in=SOCKET_IN[engine])
        login(engine)

    with subtest(f"{engine}: a bridge run by hand beside avahi pairs and finds the devices"):
        start_by_hand(engine)
        retry(lambda _: len(pairing_requests(engine)) == 1, 60)
        p = pairing_requests(engine)[0]
        p = p.get("pairing_request", p)
        assert p["client_id"] == OLD_ID, p
        user(engine, "ApprovePairing", {"client_id": p["client_id"], "request_id": p["request_id"]})
        wait_devices(engine, {PLUG: True, LAMP: True})
        assert "failed to start discovering" not in hand_log(engine), hand_log(engine)[-3000:]
        switch(engine, PLUG, True)
        avahi_ok()

    with subtest(f"{engine}: zone, label and favourite on the devices"):
        user(engine, "AddZone", {"name": "Workshop", "icon": "hammer", "device_ids": [dev_id(PLUG), dev_id(LAMP)]})
        user(engine, "SetEndpointLabel", {"device_id": dev_id(LAMP), "endpoint_id": "1", "label": "Bench lamp"})
        user(engine, "AddFavorite", {"device_id": dev_id(PLUG), "endpoint_id": "1", "service_id": "on_off"})
        before = user_data(engine)
        machine.log(json.dumps(before))
        assert before["zones"] and before["favourites"] and before["labels"][LAMP], before

    with subtest(f"{engine}: a refused setting does not unpair the old client"):
        stop_by_hand(engine)
        wait_client(engine, OLD_ID, False)
        set_lamp(False)
        for bad in ({"debug": "yes"}, {"debug": True, "extra": 1}):
            err = call_fails(engine, "Install", {
                "client_id": CLIENT, "woodhouse_client_id": OLD_ID,
                "config_json": json.dumps(bad), "accept_permissions": True})
            machine.log(err)
        assert wh_clients(engine)[OLD_ID].get("paired"), "a refused install unpaired the client"

    with subtest(f"{engine}: takeover keeps the devices and what is attached to them"):
        call(engine, "Install", {
            "client_id": CLIENT, "woodhouse_client_id": OLD_ID,
            "config_json": "{}", "accept_permissions": True})
        wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING")
        wait_client(engine, OLD_ID, True)
        assert CLIENT not in wh_clients(engine), "a second client record was made"
        assert pairing_requests(engine) == [], "a pairing request was shown"
        wait_devices(engine, {PLUG: True, LAMP: False})
        assert user_data(engine) == before, (before, user_data(engine))
        switch(engine, PLUG, False)
        log = logs(engine, CLIENT)
        machine.log(log)
        assert "failed to start discovering" not in log and "failed to discover" not in log, log
        avahi_ok()

    with subtest(f"{engine}: a device switched back on is found again by mDNS"):
        set_lamp(True)
        wait_devices(engine, {PLUG: True, LAMP: True}, timeout=180)
        assert user_data(engine) == before, (before, user_data(engine))
        switch(engine, LAMP, True)

    with subtest(f"{engine}: the debug setting applies"):
        call(engine, "ConfigureClient", {"client_id": CLIENT, "config_json": json.dumps({"debug": True})})
        wait_devices(engine, {PLUG: True, LAMP: True})
        retry(lambda _: "DEBU" in logs(engine, CLIENT), 60)

    with subtest(f"{engine}: the old process cannot come back"):
        start_by_hand(engine)
        machine.sleep(15)
        machine.log(hand_log(engine)[-3000:])
        assert wh_clients(engine)[OLD_ID].get("online"), "the old process displaced the installed client"
        switch(engine, PLUG, True)
        stop_by_hand(engine)

    with subtest(f"{engine}: stops cleanly and starts again with its devices"):
        _status, cid = state(engine, CLIENT)
        call(engine, "StopClient", {"client_id": CLIENT})
        retry(lambda _: not inspect(engine, cid)["State"]["Running"], 30)
        # 137 would mean it ignored SIGTERM and was killed.
        code = inspect(engine, cid)["State"]["ExitCode"]
        assert code == 0, code
        call(engine, "StartClient", {"client_id": CLIENT})
        wait_devices(engine, {PLUG: True, LAMP: True})
        assert user_data(engine)["zones"] == before["zones"]

    with subtest(f"{engine}: no firewall ports are asked for, avahi still fine"):
        assert not call_json(engine, "GetFirewall").get("rules"), call_json(engine, "GetFirewall")
        avahi_ok()

    call(engine, "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_DELETE"})
    stop_core(engine)


run_engine("podman")
run_engine("docker")
