# Fake zigbee2mqtt for the VM tests: the frontend WebSocket at /api that the
# Zigbee bridge connects to, with two devices, a dimmable light and a plug.
# Standard library only. Runs inside a network namespace.
#
#   python3 fake-z2m.py [port]
#
# The bridge's side, as z2m does it: on connect it is sent bridge/state,
# bridge/info, bridge/devices, bridge/groups, then each device's state and
# availability. A message to "<friendly_name>/set" changes the device and the
# new state is published to every client on "<friendly_name>".
#
# For the test, over plain HTTP:
#   GET  /test/info    clients now, connections so far, "set" messages seen
#   GET  /test/state   the state of every device
#   POST /test/state   {"device": "plug", "state": {"state": "ON"}}: change a
#                      device as if it did so itself, and publish it
#   POST /test/drop    close every WebSocket client
# Anything else is a 404 (the bridge may fetch device pictures).

import base64
import hashlib
import json
import struct
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 8080
COORDINATOR = "0x00124b00000000ff"

LIGHT_IEEE = "0x00124b0000000001"
PLUG_IEEE = "0x00124b0000000002"

lock = threading.Lock()
clients = []        # [wfile, socket, write lock]
connections = 0
sets = []           # (topic, payload) of each message received


def binary(prop):
    return {"access": 7, "name": "state", "property": prop, "type": "binary",
            "value_on": "ON", "value_off": "OFF", "value_toggle": "TOGGLE"}


DEVICES = [
    {"ieee_address": COORDINATOR, "friendly_name": "Coordinator", "type": "Coordinator",
     "interview_completed": True, "interviewing": False, "supported": True,
     "network_address": 0, "definition": None},
    {"ieee_address": LIGHT_IEEE, "friendly_name": "lamp", "type": "Router",
     "interview_completed": True, "interviewing": False, "supported": True, "network_address": 4660,
     "power_source": "Mains (single phase)", "model_id": "TEST-L1", "manufacturer": "Test Co",
     "software_build_id": "1.0.0", "date_code": "20250101",
     "endpoints": {"1": {"bindings": [], "clusters": {"input": ["genOnOff", "genLevelCtrl"], "output": []},
                         "configured_reportings": []}},
     "definition": {
         "model": "TL1", "vendor": "Test Co", "description": "Example dimmable light", "supports_ota": False,
         "exposes": [
             {"type": "light", "features": [
                 binary("state"),
                 {"access": 7, "name": "brightness", "property": "brightness", "type": "numeric",
                  "value_min": 0, "value_max": 254},
                 {"access": 7, "name": "color_temp", "property": "color_temp", "type": "numeric",
                  "unit": "mired", "value_min": 153, "value_max": 500}]},
             {"access": 1, "category": "diagnostic", "name": "linkquality", "property": "linkquality",
              "type": "numeric", "unit": "lqi", "value_min": 0, "value_max": 255}],
         "options": []}},
    {"ieee_address": PLUG_IEEE, "friendly_name": "plug", "type": "Router",
     "interview_completed": True, "interviewing": False, "supported": True, "network_address": 4661,
     "power_source": "Mains (single phase)", "model_id": "TEST-P1", "manufacturer": "Test Co",
     "software_build_id": "1.0.0", "date_code": "20250101",
     "endpoints": {"1": {"bindings": [], "clusters": {"input": ["genOnOff"], "output": []},
                         "configured_reportings": []}},
     "definition": {
         "model": "TP1", "vendor": "Test Co", "description": "Example smart plug", "supports_ota": False,
         "exposes": [
             {"type": "switch", "features": [binary("state")]},
             {"access": 1, "category": "diagnostic", "name": "linkquality", "property": "linkquality",
              "type": "numeric", "unit": "lqi", "value_min": 0, "value_max": 255}],
         "options": []}},
]

state = {
    "lamp": {"state": "OFF", "brightness": 254, "color_temp": 370, "linkquality": 120},
    "plug": {"state": "OFF", "linkquality": 100},
}


def log(*a):
    print(*a, flush=True)


# WebSocket (RFC 6455), just enough for one text frame at a time.

def ws_frame(op, data):
    n = len(data)
    if n < 126:
        head = bytes([0x80 | op, n])
    elif n < 65536:
        head = bytes([0x80 | op, 126]) + struct.pack(">H", n)
    else:
        head = bytes([0x80 | op, 127]) + struct.pack(">Q", n)
    return head + data


def ws_recv(rfile):
    """(opcode, payload) of the next frame, or None at end of stream."""
    head = rfile.read(2)
    if len(head) < 2:
        return None
    op, n = head[0] & 0x0F, head[1] & 0x7F
    if n == 126:
        n = struct.unpack(">H", rfile.read(2))[0]
    elif n == 127:
        n = struct.unpack(">Q", rfile.read(8))[0]
    mask = rfile.read(4) if head[1] & 0x80 else b"\0\0\0\0"
    data = bytes(b ^ mask[i % 4] for i, b in enumerate(rfile.read(n)))
    return op, data


def send(c, topic, payload):
    data = ws_frame(1, json.dumps({"topic": topic, "payload": payload}).encode())
    with c[2]:
        c[0].write(data)
        c[0].flush()


def broadcast(topic, payload):
    with lock:
        targets = list(clients)
    for c in targets:
        try:
            send(c, topic, payload)
        except OSError:
            pass


def publish(name):
    with lock:
        payload = dict(state[name])
    broadcast(name, payload)


def hello(c):
    send(c, "bridge/state", {"state": "online"})
    send(c, "bridge/info", {
        "version": "2.0.0", "commit": "abcdef1",
        "coordinator": {"ieee_address": COORDINATOR, "type": "EZSP"},
        "permit_join": False, "permit_join_end": None})
    send(c, "bridge/devices", DEVICES)
    send(c, "bridge/groups", [])
    for name in list(state):
        with lock:
            payload = dict(state[name])
        send(c, name, payload)
        send(c, name + "/availability", {"state": "online"})


def apply_set(name, p):
    """What the device does with a /set payload."""
    s = state[name]
    if "state" in p:
        want = str(p["state"]).upper()
        s["state"] = ("OFF" if s["state"] == "ON" else "ON") if want == "TOGGLE" else want
    if name == "lamp":
        if "brightness" in p:
            s["brightness"] = int(p["brightness"])
            if "state" not in p:
                s["state"] = "ON" if s["brightness"] > 0 else "OFF"
        if "color_temp" in p:
            s["color_temp"] = int(p["color_temp"])


def on_message(raw):
    msg = json.loads(raw)
    topic, payload = msg.get("topic", ""), msg.get("payload")
    log(f"received {topic}: {json.dumps(payload)}")
    with lock:
        sets.append([topic, payload])
    if topic.endswith("/set") and topic[:-4] in state and isinstance(payload, dict):
        name = topic[:-4]
        with lock:
            apply_set(name, payload)
        publish(name)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def reply(self, body, code=200):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/api" and self.headers.get("Upgrade", "").lower() == "websocket":
            return self.websocket()
        if self.path == "/test/info":
            with lock:
                return self.reply({"clients": len(clients), "connections": connections, "sets": sets})
        if self.path == "/test/state":
            with lock:
                return self.reply(state)
        self.send_error(404)

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
        if self.path == "/test/state":
            name = body["device"]
            if name not in state:
                return self.reply({"error": "no such device"}, 404)
            with lock:
                state[name].update(body["state"])
            log(f"test changed {name}: {json.dumps(body['state'])}")
            publish(name)
            return self.reply({"ok": True})
        if self.path == "/test/drop":
            with lock:
                targets = list(clients)
            log(f"test dropping {len(targets)} clients")
            for c in targets:
                try:
                    with c[2]:
                        c[0].write(ws_frame(8, struct.pack(">H", 1001)))
                        c[0].flush()
                    c[1].shutdown(2)
                except OSError:
                    pass
            return self.reply({"dropped": len(targets)})
        self.send_error(404)

    def websocket(self):
        global connections
        key = self.headers["Sec-WebSocket-Key"]
        accept = base64.b64encode(hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest())
        self.send_response(101)
        self.send_header("Upgrade", "websocket")
        self.send_header("Connection", "Upgrade")
        self.send_header("Sec-WebSocket-Accept", accept.decode())
        self.end_headers()
        self.wfile.flush()
        self.close_connection = True
        c = [self.wfile, self.connection, threading.Lock()]
        with lock:
            clients.append(c)
            connections += 1
            n = connections
        log(f"client connected from {self.client_address[0]} (connection {n})")
        try:
            hello(c)
            while True:
                f = ws_recv(self.rfile)
                if f is None or f[0] == 8:
                    return
                if f[0] == 9:
                    with c[2]:
                        c[0].write(ws_frame(10, f[1]))
                        c[0].flush()
                elif f[0] == 1:
                    on_message(f[1])
        except (OSError, ValueError) as e:
            log(f"client error: {e!r}")
        finally:
            with lock:
                if c in clients:
                    clients.remove(c)
            log("client disconnected")

    def log_message(self, *a):
        pass


ThreadingHTTPServer.allow_reuse_address = True
ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()
