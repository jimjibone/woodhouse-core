# Fake Shelly Plus Plug UK devices for the VM tests: the Gen 2 HTTP and
# WebSocket RPC API the bridge uses, and an mDNS responder announcing each
# device as _http._tcp. Standard library only. Runs inside a network
# namespace; each address the namespace has from the list is one device, so
# removing an address takes that device off the network.
#
#   python3 fake-shelly.py '{"192.0.2.20": "020000000020", ...}'

import base64
import hashlib
import json
import socket
import struct
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DEVICES = json.loads(sys.argv[1])  # ip -> MAC (12 hex digits, upper case)
GROUP = "224.0.0.251"
lock = threading.Lock()
power = {ip: False for ip in DEVICES}
sockets = {ip: [] for ip in DEVICES}  # open WebSocket connections: (wfile, socket)


def host(ip):
    return f"ShellyPlusPlugUK-{DEVICES[ip]}"


def config(ip):
    return {
        "switch:0": {"id": 0, "name": None, "in_mode": "detached"},
        "sys": {"device": {"name": f"Example {ip}", "mac": DEVICES[ip], "fw_id": "20250101-000000/1.5.0-gabcdef1"}},
    }


def switch_status(ip):
    return {"id": 0, "source": "init", "output": power[ip], "apower": 12.0 if power[ip] else 0.0,
            "voltage": 230.0, "current": 0.05 if power[ip] else 0.0,
            "aenergy": {"total": 10.0, "by_minute": [0.0, 0.0, 0.0], "minute_ts": 1}}


def status(ip):
    return {"switch:0": switch_status(ip), "sys": {"mac": DEVICES[ip], "available_updates": {}}}


def rpc(ip, req):
    method, params = req.get("method"), req.get("params") or {}
    if method == "Shelly.GetConfig":
        return {"result": config(ip)}
    if method == "Shelly.GetStatus":
        return {"result": status(ip)}
    if method in ("Switch.Set", "Switch.Toggle"):
        if params.get("id") != 0:
            return {"error": {"code": -105, "message": "Argument 'id', value 1 not found!"}}
        with lock:
            was = power[ip]
            power[ip] = bool(params["on"]) if method == "Switch.Set" else not was
        notify(ip)
        return {"result": {"was_on": was}}
    return {"error": {"code": 404, "message": f"No handler for {method}"}}


def frame(ip, req, answer):
    return dict(answer, id=req.get("id"), src=host(ip).lower(), dst=req.get("src"))


# WebSocket (RFC 6455), just enough for one text frame at a time.

def ws_send(wfile, text):
    data = text.encode()
    n = len(data)
    head = bytes([0x81, n]) if n < 126 else (bytes([0x81, 126]) + struct.pack(">H", n) if n < 65536
                                            else bytes([0x81, 127]) + struct.pack(">Q", n))
    wfile.write(head + data)
    wfile.flush()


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


def notify(ip):
    msg = json.dumps({"src": host(ip).lower(), "dst": "woodhouse-4", "method": "NotifyStatus",
                      "params": {"ts": time.time(), "switch:0": switch_status(ip)}})
    for c in list(sockets[ip]):
        try:
            ws_send(c[0], msg)
        except OSError:
            pass


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def ip(self):
        return self.connection.getsockname()[0]

    def reply(self, body):
        data = json.dumps(body).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        ip = self.ip()
        if self.path == "/shelly":
            return self.reply({"name": f"Example {ip}", "id": host(ip).lower(), "mac": DEVICES[ip],
                               "model": "SNPL-00112UK", "gen": 2, "fw_id": "20250101-000000/1.5.0-gabcdef1",
                               "ver": "1.5.0", "app": "PlusPlugUK", "auth_en": False, "auth_domain": None})
        if self.path == "/rpc" and self.headers.get("Upgrade", "").lower() == "websocket":
            return self.websocket(ip)
        self.send_error(404)

    def do_POST(self):
        ip = self.ip()
        req = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
        self.reply(frame(ip, req, rpc(ip, req)))

    def websocket(self, ip):
        key = self.headers["Sec-WebSocket-Key"]
        accept = base64.b64encode(hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest())
        self.send_response(101)
        self.send_header("Upgrade", "websocket")
        self.send_header("Connection", "Upgrade")
        self.send_header("Sec-WebSocket-Accept", accept.decode())
        self.end_headers()
        self.wfile.flush()
        self.close_connection = True
        conn = (self.wfile, self.connection)
        sockets[ip].append(conn)
        try:
            while True:
                f = ws_recv(self.rfile)
                if f is None or f[0] == 8:
                    return
                if f[0] == 9:
                    self.wfile.write(bytes([0x8A, len(f[1])]) + f[1])
                    self.wfile.flush()
                elif f[0] == 1:
                    req = json.loads(f[1])
                    ws_send(self.wfile, json.dumps(frame(ip, req, rpc(ip, req))))
        except OSError:
            pass
        finally:
            if conn in sockets[ip]:
                sockets[ip].remove(conn)

    def log_message(self, *a):
        pass


# mDNS (RFC 6762): answer PTR queries for _http._tcp.local, and announce.

def name(s):
    return b"".join(bytes([len(p)]) + p.encode() for p in s.rstrip(".").split(".")) + b"\0"


def rr(owner, typ, data, flush):
    return name(owner) + struct.pack(">HHIH", typ, 0x8001 if flush else 1, 120, len(data)) + data


def response(ip):
    inst = f"{host(ip)}._http._tcp.local"
    target = f"{host(ip)}.local"
    txt = b"".join(bytes([len(t)]) + t for t in (b"gen=2", b"app=PlusPlugUK", b"ver=1.5.0"))
    answers = [
        rr("_http._tcp.local", 12, name(inst), False),
        rr(inst, 33, struct.pack(">HHH", 0, 0, 80) + name(target), True),
        rr(inst, 16, txt, True),
        rr(target, 1, socket.inet_aton(ip), True),
    ]
    return struct.pack(">HHHHHH", 0, 0x8400, 0, len(answers), 0, 0) + b"".join(answers)


def read_name(msg, off):
    labels = []
    while True:
        n = msg[off]
        if n & 0xC0 == 0xC0:
            labels.append(read_name(msg, ((n & 0x3F) << 8) | msg[off + 1])[0])
            return ".".join(labels), off + 2
        off += 1
        if n == 0:
            return ".".join(labels), off
        labels.append(msg[off:off + n].decode(errors="replace"))
        off += n


def asks_for_http(msg):
    try:
        _, flags, qd = struct.unpack(">HHH", msg[:6])
        if flags & 0x8000:
            return False
        off = 12
        for _ in range(qd):
            q, off = read_name(msg, off)
            typ = struct.unpack(">H", msg[off:off + 2])[0]
            off += 4
            if q.lower().rstrip(".") == "_http._tcp.local" and typ in (12, 255):
                return True
    except (IndexError, struct.error):
        pass
    return False


def present(ip):
    try:
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.bind((ip, 0))
        s.close()
        return True
    except OSError:
        return False


def send(ip, dest):
    # From port 5353: receivers drop multicast responses from any other port
    # (RFC 6762 section 11). Binding fails once the address is removed.
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.setsockopt(socket.IPPROTO_IP, socket.IP_MULTICAST_IF, socket.inet_aton(ip))
    s.setsockopt(socket.IPPROTO_IP, socket.IP_MULTICAST_TTL, 255)
    try:
        s.bind((ip, 5353))
        s.sendto(response(ip), dest)
    except OSError as e:
        print(f"{ip}: no reply sent: {e}", flush=True)
    finally:
        s.close()


def mdns():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("", 5353))
    s.setsockopt(socket.IPPROTO_IP, socket.IP_ADD_MEMBERSHIP, socket.inet_aton(GROUP) + socket.inet_aton("0.0.0.0"))
    for ip in DEVICES:
        send(ip, (GROUP, 5353))
    while True:
        msg, src = s.recvfrom(9000)
        try:
            if asks_for_http(msg):
                print(f"query from {src}", flush=True)
                for ip in DEVICES:
                    # A query from a port other than 5353 wants a unicast reply.
                    send(ip, (GROUP, 5353) if src[1] == 5353 else src)
        except Exception as e:  # keep answering whatever arrives
            print(f"query from {src}: {e!r}", flush=True)


def watch():
    """Drop the connections of a device whose address was removed, as a
    device that loses power would."""
    while True:
        time.sleep(1)
        for ip in DEVICES:
            if not present(ip):
                for c in list(sockets[ip]):
                    try:
                        c[1].shutdown(socket.SHUT_RDWR)
                    except OSError:
                        pass


threading.Thread(target=mdns, daemon=True).start()
threading.Thread(target=watch, daemon=True).start()
ThreadingHTTPServer.allow_reuse_address = True
ThreadingHTTPServer(("0.0.0.0", 80), Handler).serve_forever()
