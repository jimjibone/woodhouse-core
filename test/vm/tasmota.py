# Tasmota check: the real Tasmota bridge, first run by hand (as on a host that
# predates the client store), then taken over by an install from the store,
# against fake Tasmota devices on their own network. What matters is that the
# devices, their zone, label and favourite survive the takeover although the
# container starts with an empty store. Runs with common.py prepended.

CLIENT = "woodhouse-tasmota"
OLD_ID = "tasmota"  # the id a bridge run by hand has
REPO = "localhost:5000/woodhouse/woodhouse-tasmota"
VERSION = "0.1.0"
SOCKET_IN = {"podman": "default", "docker": "flag"}

# The fake devices live in a network namespace: the bridge skips the host's
# own addresses when it sweeps.
PLUG = "192.0.2.10"     # found by the sweep
LAMP = "192.0.2.11"     # found by the sweep, switched off during the takeover
FAR = "198.51.100.10"   # routed, not on a local network: needs the setting
MACS = {PLUG: "02:00:00:00:00:10", LAMP: "02:00:00:00:00:11", FAR: "02:00:00:00:00:12"}


def dev_id(ip):
    return OLD_ID + MACS[ip].replace(":", "")


FAKE = r'''
import json, re, sys, threading, urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MACS = json.loads(sys.argv[1])
power = {ip: "OFF" for ip in MACS}

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        ip = self.connection.getsockname()[0]
        cmnd = urllib.parse.parse_qs(urllib.parse.urlparse(self.path).query).get("cmnd", [""])[0]
        if cmnd == "Status 0":
            body = {
                "Status": {"DeviceName": "Example", "FriendlyName": ["Example " + ip], "Topic": "example"},
                "StatusNET": {"Hostname": "example", "IPAddress": ip, "Mac": MACS[ip]},
                "StatusSTS": {"POWER": power[ip]},
                "StatusSNS": {"ENERGY": {"Total": 1.5, "Power": 42, "Voltage": 230, "Current": 0.18}},
            }
        else:
            m = re.fullmatch(r"(?i)power1? (on|off|toggle)", cmnd)
            if not m:
                body = {"Command": "Unknown"}
            else:
                w = m.group(1).upper()
                power[ip] = {"ON": "OFF", "OFF": "ON"}[power[ip]] if w == "TOGGLE" else w
                body = {"POWER": power[ip]}
        data = json.dumps(body).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *a):
        pass

ThreadingHTTPServer(("0.0.0.0", 80), H).serve_forever()
'''


def start_devices():
    machine.succeed(
        "ip netns add tas",
        "ip link add tas0 type veth peer name eth0 netns tas",
        "ip addr add 192.0.2.1/24 dev tas0",
        "ip link set tas0 up",
        "ip -n tas link set lo up",
        f"ip -n tas addr add {PLUG}/24 dev eth0",
        "ip -n tas link set eth0 up",
        f"ip -n tas addr add {LAMP}/24 dev eth0",
        f"ip -n tas addr add {FAR}/32 dev lo",
        f"ip route add {FAR}/32 via {PLUG}",
        f"echo {shlex.quote(FAKE)} > /tmp/fake-tasmota.py",
        "systemd-run --collect --unit=fake-tasmota -p NetworkNamespacePath=/run/netns/tas "
        f"$(command -v python3) /tmp/fake-tasmota.py {shlex.quote(json.dumps(MACS))}",
    )
    for ip in MACS:
        machine.wait_until_succeeds(f"curl -sf -m 2 'http://{ip}/cm?cmnd=Status%200'", timeout=30)


def set_lamp(on):
    machine.succeed(f"ip -n tas addr {'add' if on else 'del'} {LAMP}/24 dev eth0")


def real_power(ip):
    out = machine.succeed(f"curl -sf -m 2 'http://{ip}/cm?cmnd=Status%200'")
    return json.loads(out)["StatusSTS"]["POWER"]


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


def wait_devices(engine, want, timeout=60):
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
    assert real_power(ip) == ("ON" if on else "OFF"), real_power(ip)


def start_by_hand(engine):
    api = ENGINES[engine][1]
    store = f"{HOME}/tasmota-{engine}"
    machine.succeed(f"install -d -o woodhouse -g woodhouse {store}")
    machine.succeed(
        f"systemd-run --unit=tasmota-{engine} --uid={UID} --gid={UID} "
        f"woodhouse-tasmota --store {store} --addr localhost:{api}")


def stop_by_hand(engine):
    machine.succeed(f"systemctl stop tasmota-{engine}; systemctl reset-failed tasmota-{engine} || true")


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
start_devices()
image_ref = push_image("/etc/tasmota-image", REPO, VERSION)
publish_catalogue([{"id": CLIENT, "versions": [{
    "version": VERSION,
    "image": image_ref,
    "published": "2026-01-01T00:00:00Z",
    "manifest": json.loads(machine.succeed("cat /etc/tasmota-client.json")),
}]}])


def run_engine(engine):
    with subtest(f"{engine}: core up"):
        start_core(engine, socket_in=SOCKET_IN[engine])
        login(engine)

    with subtest(f"{engine}: a bridge run by hand pairs and finds the local devices"):
        start_by_hand(engine)
        retry(lambda _: len(pairing_requests(engine)) == 1, 60)
        p = pairing_requests(engine)[0]
        p = p.get("pairing_request", p)
        assert p["client_id"] == OLD_ID, p
        user(engine, "ApprovePairing", {"client_id": p["client_id"], "request_id": p["request_id"]})
        wait_devices(engine, {PLUG: True, LAMP: True})
        assert dev_id(FAR) not in devices(engine), "a device outside the local networks was found"
        switch(engine, PLUG, True)

    with subtest(f"{engine}: zone, label and favourite on the devices"):
        user(engine, "AddZone", {"name": "Workshop", "icon": "hammer", "device_ids": [dev_id(PLUG), dev_id(LAMP)]})
        user(engine, "SetEndpointLabel", {"device_id": dev_id(LAMP), "endpoint_id": "1", "label": "Bench lamp"})
        user(engine, "AddFavorite", {"device_id": dev_id(PLUG), "endpoint_id": "1", "service_id": "on_off"})
        before = user_data(engine)
        machine.log(json.dumps(before))
        assert len(before["zones"]) >= 1 and before["favourites"] and before["labels"][LAMP], before

    with subtest(f"{engine}: takeover needs the old id, and is refused as a second client"):
        stop_by_hand(engine)
        wait_client(engine, OLD_ID, False)
        set_lamp(False)
        # A setting the schema refuses never reaches the container.
        for bad in ({"scan_ranges": ["10.0.0.0/8"]}, {"devices": ["plug.example"]}, {"scan_interval_hours": -1}):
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
        machine.log(logs(engine, CLIENT))

    with subtest(f"{engine}: a device that was off is found by a manual scan"):
        set_lamp(True)
        as_wh(f"whctl -p {engine} action {OLD_ID}bridge 1 pairing --command start"
              f" || whctl -p {engine} action {OLD_ID}bridge 0 pairing --command start")
        wait_devices(engine, {PLUG: True, LAMP: True})
        assert user_data(engine) == before, (before, user_data(engine))
        switch(engine, LAMP, True)

    with subtest(f"{engine}: the device address setting reaches another network"):
        call(engine, "ConfigureClient", {
            "client_id": CLIENT,
            "config_json": json.dumps({"devices": [FAR], "scan_interval_hours": 0, "debug": True})})
        wait_devices(engine, {PLUG: True, LAMP: True, FAR: True}, timeout=90)
        switch(engine, FAR, True)

    with subtest(f"{engine}: the old process cannot come back"):
        start_by_hand(engine)
        machine.sleep(15)
        machine.log(machine.succeed(f"journalctl -u tasmota-{engine} --no-pager -o cat | tail -15"))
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
        wait_devices(engine, {PLUG: True, LAMP: True, FAR: True}, timeout=90)
        assert user_data(engine)["zones"] == before["zones"]

    with subtest(f"{engine}: no firewall ports are asked for"):
        assert not call_json(engine, "GetFirewall").get("rules"), call_json(engine, "GetFirewall")

    call(engine, "Uninstall", {"client_id": CLIENT, "data": "DATA_ON_UNINSTALL_DELETE"})
    stop_core(engine)


run_engine("podman")
run_engine("docker")
