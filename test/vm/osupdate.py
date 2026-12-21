# The OS update flow, as the System page and the apps drive it: core forwards
# SystemService to the fake agent. Runs with common.py prepended.

import time

AGENT_SOCKET = f"{RUNTIME}/fake-agent.sock"
OLD, NEW = "2027.01.0", "2027.01.1"
IDLE = "OS_UPDATE_PHASE_IDLE"


# A whctl call takes seconds in the VM, so each stage of an update has to last
# well beyond a few calls for every phase to be seen.
STEP = "60s"


def start_agent(*flags):
    machine.succeed("systemctl stop fakeagent 2>/dev/null || true")
    machine.succeed("systemctl reset-failed fakeagent 2>/dev/null || true")
    machine.succeed(f"rm -f {AGENT_SOCKET}")
    machine.succeed(
        f"systemd-run --collect --unit=fakeagent --uid={UID} --gid={UID} "
        f"fakeagent --socket {AGENT_SOCKET} --log /tmp/fakeagent.log --update-step {STEP} {' '.join(flags)}"
    )
    machine.wait_until_succeeds(f"test -S {AGENT_SOCKET}")


def system(method, req=None):
    data = "" if req is None else shlex.quote(json.dumps(req))
    return json.loads(as_wh(f"whctl -p podman call SystemService/{method} {data}"))


def refused(method):
    status, out, err = as_wh_status(f"whctl -p podman call SystemService/{method}")
    assert status != 0, f"{method} unexpectedly succeeded: {out}"
    assert "failedprecondition" in err.lower().replace(" ", ""), err


def update_status():
    """protojson leaves out zero values, so they are filled in here."""
    began = time.monotonic()
    s = system("GetUpdateStatus")
    machine.log(f"GetUpdateStatus took {time.monotonic() - began:.1f}s")
    return {
        "current": get(s, "currentVersion", "current_version", default=""),
        "available": get(s, "availableVersion", "available_version", default=""),
        "installed": get(s, "installedVersion", "installed_version", default=""),
        "phase": get(s, "phase", default=IDLE),
        "progress": get(s, "progressPercent", "progress_percent", default=0),
        "hold": get(s, "holdClients", "hold_clients", default=False),
        "auto": get(s, "auto", default=False),
    }


def follow():
    """Poll until idle; return the phases seen, each once, and the last status."""
    phases, progressed = [], False
    for _ in range(600):
        s = update_status()
        machine.log(f"update status: {s}")
        if s["phase"] == IDLE:
            return phases, progressed, s
        assert s["hold"] or s["phase"] == "OS_UPDATE_PHASE_CHECKING", s
        progressed = progressed or 0 < s["progress"] < 100
        if s["phase"] not in phases:
            phases.append(s["phase"])
        machine.sleep(1)
    raise Exception(f"the updater never went idle: {phases}")


def phase_names(*names):
    return [f"OS_UPDATE_PHASE_{n}" for n in names]


def check():
    s = update_status()
    assert (s["current"], s["available"], s["phase"]) == (OLD, "", IDLE), s
    refused("InstallUpdate")
    system("CheckForUpdate")
    _phases, _progressed, s = follow()
    assert (s["current"], s["available"], s["hold"]) == (OLD, NEW, False), s


boot_vm()
publish_catalogue([])
start_agent()
start_core("podman", socket_in="default", agent_socket=AGENT_SOCKET)
login("podman")

with subtest("a check finds a version"):
    check()

with subtest("install goes to the new version by itself"):
    system("InstallUpdate")
    refused("InstallUpdate")
    refused("CheckForUpdate")
    phases, progressed, s = follow()
    assert phases == phase_names("DOWNLOADING", "INSTALLING", "REBOOTING", "TRIAL"), phases
    assert progressed, "no progress was reported"
    assert (s["current"], s["available"], s["installed"], s["hold"]) == (NEW, "", "", False), s

with subtest("automatic updates switch"):
    assert update_status()["auto"]
    system("SetUpdatePolicy", {"auto": False})
    assert not update_status()["auto"]

with subtest("install that waits for a reboot"):
    start_agent("--hold-reboot")
    retry(lambda _: as_wh_status("whctl -p podman call SystemService/GetUpdateStatus")[0] == 0, 60)
    check()
    system("InstallUpdate")
    phases, _progressed, s = follow()
    assert phases == phase_names("DOWNLOADING", "INSTALLING"), phases
    assert (s["current"], s["available"], s["installed"], s["hold"]) == (OLD, "", NEW, False), s
    system("Reboot")
    phases, _progressed, s = follow()
    assert phases == phase_names("REBOOTING", "TRIAL"), phases
    assert (s["current"], s["installed"]) == (NEW, ""), s
