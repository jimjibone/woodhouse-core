# Zigbee check: the real Zigbee bridge, first run by hand (as on a host that
# predates the client store), then taken over by an install from the store,
# against a fake zigbee2mqtt (fake-z2m.py: the frontend WebSocket, a dimmable
# light and a plug) on its own network. The installed bridge has the engine's
# default network (permission "outbound"), not the host's: it reaches the fake
# through the engine's NAT. Runs with common.py prepended.

import re

CLIENT = "woodhouse-zigbee"
OLD_ID = "zigbee"  # the id a bridge run by hand has
REPO = "localhost:5000/woodhouse/woodhouse-zigbee"
VERSION = "0.1.0"
SOCKET_IN = {"podman": "default", "docker": "flag"}

Z2M = "192.0.2.30"
Z2M_ADDR = f"{Z2M}:8080"

# Device ids are "zigbee" plus the IEEE address without its 0x prefix.
LAMP = "lamp"   # switched on and dimmed from core, switched at the fake
PLUG = "plug"
IDS = {LAMP: "zigbee00124b0000000001", PLUG: "zigbee00124b0000000002"}


def dev_id(name):
    return IDS[name]


def start_z2m():
    machine.succeed(
        "ip netns add z2m",
        "ip link add z2m0 type veth peer name eth0 netns z2m",
        "ip addr add 192.0.2.1/24 dev z2m0",
        "ip link set z2m0 up",
        "ip -n z2m link set lo up",
        f"ip -n z2m addr add {Z2M}/24 dev eth0",
        "ip -n z2m link set eth0 up",
        "systemd-run --collect --unit=fake-z2m -p NetworkNamespacePath=/run/netns/z2m "
        "$(command -v python3) /etc/fake-z2m.py 8080",
    )
    machine.wait_until_succeeds(f"curl -sf -m 2 http://{Z2M_ADDR}/test/info", timeout=30)


def z2m_info():
    return json.loads(machine.succeed(f"curl -sf -m 5 http://{Z2M_ADDR}/test/info"))


def z2m_state():
    return json.loads(machine.succeed(f"curl -sf -m 5 http://{Z2M_ADDR}/test/state"))


def z2m_change(name, state):
    """Change a device at the fake, as the device itself would."""
    req = json.dumps({"device": name, "state": state})
    machine.succeed(f"curl -sf -m 5 -d {shlex.quote(req)} http://{Z2M_ADDR}/test/state")


def z2m_drop():
    machine.succeed(f"curl -sf -m 5 -X POST http://{Z2M_ADDR}/test/drop")


def z2m_log():
    return machine.succeed("journalctl -u fake-z2m --no-pager -o cat")


def devices(engine):
    return {d["id"]: d for d in parse_json_stream(as_wh(f"whctl -p {engine} devices --defaults"))}


def find_attr(dev, ep, svc, attr):
    """The JSON of an attribute's value, wherever the device JSON nests it
    below the endpoint and service with these ids; None if absent."""
    def walk(v, path):
        if isinstance(v, dict):
            here = path + [v["id"]] if isinstance(v.get("id"), str) else path
            if v.get("id") == attr and "value" in v and ep in path and svc in path:
                return json.dumps(v["value"])
            for x in v.values():
                r = walk(x, here)
                if r is not None:
                    return r
        elif isinstance(v, list):
            for x in v:
                r = walk(x, path)
                if r is not None:
                    return r
        return None
    return walk(dev, [])


def online(dev):
    r = find_attr(dev, "0", "online", "online")
    if r is None:
        # The online service's own id may differ: find the attribute anywhere.
        def walk(v):
            if isinstance(v, dict):
                if v.get("id") == "online" and "value" in v:
                    return json.dumps(v["value"])
                for x in v.values():
                    r = walk(x)
                    if r is not None:
                        return r
            elif isinstance(v, list):
                for x in v:
                    r = walk(x)
                    if r is not None:
                        return r
            return None
        r = walk(dev)
    return None if r is None else "true" in r


def wait_devices(engine, want, timeout=90):
    """want: name -> whether it must be online."""
    def ok(_):
        devs = devices(engine)
        got = {n: online(devs[dev_id(n)]) if dev_id(n) in devs else None for n in want}
        machine.log(f"{engine}: devices {got}")
        return got == want
    try:
        retry(ok, timeout)
    except Exception:
        machine.log(json.dumps(devices(engine)))
        machine.log(core_log(engine)[-4000:])
        machine.log(z2m_log()[-3000:])
        raise


def core_value(engine, name, ep, svc, attr):
    """An attribute as core has it: "true", "false" or a number as text."""
    return find_attr(devices(engine).get(dev_id(name), {}), ep, svc, attr)


def wait_core(engine, name, ep, svc, attr, want, timeout=60):
    def ok(_):
        got = core_value(engine, name, ep, svc, attr)
        machine.log(f"{engine}: {name} {svc}.{attr} = {got}")
        return got is not None and want(got)
    try:
        retry(ok, timeout)
    except Exception:
        machine.log(json.dumps(devices(engine).get(dev_id(name), {})))
        machine.log(z2m_log()[-3000:])
        raise


def number(got):
    """The number in an attribute's JSON, whatever wraps it."""
    m = re.search(r"-?\d+(\.\d+)?", got)
    return None if m is None else float(m.group(0))


def is_on(on):
    return lambda got: ("true" in got) == on


def user(engine, method, req):
    return as_wh(f"whctl -p {engine} call UserService/{method} {shlex.quote(json.dumps(req))}")


def act(engine, name, svc, setting):
    as_wh(f"whctl -p {engine} action {dev_id(name)} 1 {svc} --set {setting}")


def start_by_hand(engine):
    api = ENGINES[engine][1]
    store = f"{HOME}/zigbee-{engine}"
    machine.succeed(f"install -d -o woodhouse -g woodhouse {store}")
    # The bridge saves what z2m sends it as files in its working directory.
    machine.succeed(
        f"systemd-run --unit=zigbee-{engine} --uid={UID} --gid={UID} -p WorkingDirectory={store} "
        f"woodhouse-zigbee --store {store} --addr localhost:{api} --id {OLD_ID} "
        f"--ws-addr {Z2M_ADDR} --web-addr {Z2M_ADDR}")


def stop_by_hand(engine):
    machine.succeed(f"systemctl stop zigbee-{engine}; systemctl reset-failed zigbee-{engine} || true")


def hand_log(engine):
    return machine.succeed(f"journalctl -u zigbee-{engine} --no-pager -o cat")


def user_data(engine):
    """What the user attached to the devices: zones, labels, favourites."""
    zones = parse_json_stream(as_wh(f"whctl -p {engine} zones"))
    favs = parse_json_stream(as_wh(f"whctl -p {engine} favorites"))
    labels = {n: "Bench lamp" in json.dumps(devices(engine).get(dev_id(n), {})) for n in (PLUG, LAMP)}
    zones = sorted(json.dumps(z, sort_keys=True) for z in zones)
    # Only which services are favourites: the rest is live state.
    favs = sorted(f["device_service"]["key"] for f in favs if "device_service" in f)
    return {"zones": zones, "favourites": favs, "labels": labels}


def wait_client(engine, cid, want_online, timeout=60):
    retry(lambda _: bool(wh_clients(engine).get(cid, {}).get("online")) == want_online, timeout)


boot_vm()
start_z2m()

image_ref = push_image("/etc/zigbee-image", REPO, VERSION)
publish_catalogue([{"id": CLIENT, "versions": [{
    "version": VERSION,
    "image": image_ref,
    "published": "2026-01-01T00:00:00Z",
    "manifest": json.loads(machine.succeed("cat /etc/zigbee-client.json")),
}]}])


def run_engine(engine):
    # Both engines share the one fake.
    z2m_change(PLUG, {"state": "OFF"})
    z2m_change(LAMP, {"state": "OFF", "brightness": 254})

    with subtest(f"{engine}: core up"):
        start_core(engine, socket_in=SOCKET_IN[engine])
        login(engine)

    with subtest(f"{engine}: a bridge run by hand pairs and finds the devices"):
        start_by_hand(engine)
        retry(lambda _: len(pairing_requests(engine)) == 1, 60)
        p = pairing_requests(engine)[0]
        p = p.get("pairing_request", p)
        assert p["client_id"] == OLD_ID, p
        user(engine, "ApprovePairing", {"client_id": p["client_id"], "request_id": p["request_id"]})
        wait_devices(engine, {PLUG: True, LAMP: True})
        machine.log(hand_log(engine)[-3000:])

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
        for bad in ({"debug": "yes"}, {"debug": True, "extra": 1}):
            err = call_fails(engine, "Install", {
                "client_id": CLIENT, "woodhouse_client_id": OLD_ID,
                "config_json": json.dumps(bad), "accept_permissions": True})
            machine.log(err)
        assert wh_clients(engine)[OLD_ID].get("paired"), "a refused install unpaired the client"

    with subtest(f"{engine}: takeover keeps the devices and what is attached to them"):
        call(engine, "Install", {
            "client_id": CLIENT, "woodhouse_client_id": OLD_ID,
            "config_json": json.dumps({"websocket_address": Z2M_ADDR}), "accept_permissions": True})
        wait_status(engine, CLIENT, "CONTAINER_STATUS_RUNNING")
        wait_client(engine, OLD_ID, True)
        assert CLIENT not in wh_clients(engine), "a second client record was made"
        assert pairing_requests(engine) == [], "a pairing request was shown"
        wait_devices(engine, {PLUG: True, LAMP: True})
        assert user_data(engine) == before, (before, user_data(engine))
        assert z2m_info()["clients"] == 1, z2m_info()
        machine.log(logs(engine, CLIENT))

    with subtest(f"{engine}: the container has the engine's own network and no firewall ports"):
        _status, cid = state(engine, CLIENT)
        mode = inspect(engine, cid)["HostConfig"]["NetworkMode"]
        machine.log(f"network mode: {mode}")
        assert mode not in ("host", "none"), mode
        assert not call_json(engine, "GetFirewall").get("rules"), call_json(engine, "GetFirewall")

    with subtest(f"{engine}: a command from core reaches the fake"):
        act(engine, PLUG, "on_off", "on=true")
        retry(lambda _: z2m_state()[PLUG]["state"] == "ON", 30)
        wait_core(engine, PLUG, "1", "on_off", "on", is_on(True))
        act(engine, LAMP, "light", "on=true")
        retry(lambda _: z2m_state()[LAMP]["state"] == "ON", 30)
        act(engine, LAMP, "light", "brightness=50")
        retry(lambda _: z2m_state()[LAMP]["brightness"] == 127, 30)
        wait_core(engine, LAMP, "1", "light", "brightness", lambda got: number(got) == 50)
        machine.log(z2m_log()[-2000:])

    with subtest(f"{engine}: a change at the fake shows up in core"):
        z2m_change(PLUG, {"state": "OFF"})
        wait_core(engine, PLUG, "1", "on_off", "on", is_on(False))
        z2m_change(PLUG, {"state": "ON"})
        wait_core(engine, PLUG, "1", "on_off", "on", is_on(True))
        z2m_change(LAMP, {"state": "OFF"})
        wait_core(engine, LAMP, "1", "light", "on", is_on(False))

    with subtest(f"{engine}: the bridge reconnects when z2m drops it"):
        seen = z2m_info()["connections"]
        z2m_drop()
        retry(lambda _: z2m_info()["connections"] > seen and z2m_info()["clients"] == 1, 60)
        wait_devices(engine, {PLUG: True, LAMP: True})
        z2m_change(PLUG, {"state": "OFF"})
        wait_core(engine, PLUG, "1", "on_off", "on", is_on(False))
        act(engine, PLUG, "on_off", "on=true")
        retry(lambda _: z2m_state()[PLUG]["state"] == "ON", 30)
        assert user_data(engine) == before, (before, user_data(engine))

    with subtest(f"{engine}: the debug setting applies"):
        call(engine, "ConfigureClient", {"client_id": CLIENT, "config_json": json.dumps(
            {"websocket_address": Z2M_ADDR, "debug": True})})
        wait_devices(engine, {PLUG: True, LAMP: True})
        retry(lambda _: "DEBU" in logs(engine, CLIENT), 60)

    with subtest(f"{engine}: the old process cannot come back"):
        start_by_hand(engine)
        machine.sleep(15)
        machine.log(hand_log(engine)[-3000:])
        assert wh_clients(engine)[OLD_ID].get("online"), "the old process displaced the installed client"
        act(engine, PLUG, "on_off", "on=false")
        retry(lambda _: z2m_state()[PLUG]["state"] == "OFF", 30)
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
        assert not call_json(engine, "GetFirewall").get("rules"), call_json(engine, "GetFirewall")

    call(engine, "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_DELETE"})
    stop_core(engine)


run_engine("podman")
run_engine("docker")
