#!/usr/bin/env python3
"""Exercise Phase 3 cross-member operations inside member A of the retained nested lab."""

# TESTMASTER: id=k7d-lab.phase3-live-move tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-evacuation tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-distributed tier=standard parallel=no

import argparse
import json
import os
import shlex
import subprocess
import sys
import time
import uuid

A = os.environ.get("K7D_MEMBER_A", "k7d-lab-a")
B = os.environ.get("K7D_MEMBER_B", "k7d-lab-b")
B_IP = os.environ.get("K7D_B_IP", "10.77.70.154")
IMAGE = os.environ.get("K7D_IMAGE", "ubuntu-24.04-k7d-s")
POOL = os.environ.get("POOL", "lab")
CASES = ("phase3-live-move", "phase3-evacuation", "phase3-distributed")
NATIVE = """import json,socket,sys
with socket.socket(socket.AF_UNIX) as sock:
    sock.settimeout(5)
    sock.connect('/run/k7d/k7d.sock')
    sock.sendall((json.dumps({'op':sys.argv[1]})+'\\n').encode())
    result=json.loads(sock.makefile().readline())
    if result['status']=='error': raise RuntimeError(result['message'])
    print(json.dumps(result))
"""


def require(ok, detail):
    if not ok:
        raise RuntimeError(detail)


def run(*args, timeout=100, check=True):
    result = subprocess.run(
        args, text=True, capture_output=True, timeout=timeout, check=False
    )
    if check and result.returncode:
        raise RuntimeError(
            f"{shlex.join(args)}: {result.stderr.strip()} {result.stdout.strip()}"
        )
    return result


def on(member, *args, **kwargs):
    if member == A:
        return run(*args, **kwargs)
    require(member == B, f"unknown lab member {member}")
    return run(
        "ssh",
        "-n",
        "-o",
        "BatchMode=yes",
        "-o",
        "ConnectTimeout=4",
        f"root@{B_IP}",
        shlex.join(args),
        **kwargs,
    )


def inc(*args, **kwargs):
    return run("incus", *args, **kwargs)


def until(message, probe, limit=40):
    end = time.monotonic() + limit
    while time.monotonic() < end:
        if probe():
            return
        time.sleep(0.5)
    raise RuntimeError(f"timed out waiting for {message}")


def native(member, op):
    return json.loads(on(member, "python3", "-c", NATIVE, op).stdout)


def members():
    return {
        m["server_name"]: m
        for m in json.loads(inc("cluster", "list", "-f", "json").stdout)
    }


def preflight():
    info = json.loads(inc("query", "/1.0").stdout)
    env = info["environment"]
    require(
        env["server_clustered"] and env["server_name"] == A and A != B,
        "require the nested A/B cluster",
    )
    require(
        "instance_group_fork" in info["api_extensions"],
        "Phase 3 API extension required",
    )
    def both_online():
        cluster = members()
        require(set(cluster) == {A, B}, f"expected lab members {A} and {B}: {cluster}")
        return all(member["status"].lower() == "online" for member in cluster.values())

    # Daemon recovery completes before the next cluster heartbeat refreshes member status.
    until("fresh online heartbeats from both lab members", both_online, limit=15)
    cluster = members()
    require(on(B, "hostname").stdout.strip() == B, "SSH did not reach member B")
    for m in (A, B):
        identity = json.loads(inc("query", f"/1.0?target={m}").stdout)["environment"]
        require(
            identity["server_name"] == m and "k7d" in identity["driver"],
            f"{m} lacks k7d",
        )
        require(
            json.loads(inc("query", f"/1.0/storage-pools/{POOL}?target={m}").stdout)[
                "driver"
            ]
            == "dir",
            f"{m} requires a member-local dir pool",
        )
        print(
            f"MEMBER {m} roles={cluster[m]['roles']} "
            f"incus={on(m, 'cat', '/opt/incus-k7d/REVISION').stdout.strip()} "
            f"k7d={on(m, 'cat', '/usr/local/share/k7d/COMMIT').stdout.strip()}",
            flush=True,
        )


class Fixture:
    def __init__(self):
        self.project = f"k7d-acc-xh-{uuid.uuid4().hex[:10]}"
        self.owned = set()

    def cli(self, *args, **kwargs):
        return inc("--project", self.project, *args, **kwargs)

    def __enter__(self):
        inc(
            "project",
            "create",
            self.project,
            "-c",
            "features.images=false",
            "-c",
            "features.profiles=false",
        )
        return self

    def __exit__(self, *_):
        for name in sorted(self.owned):
            self.cli("delete", "--force", name)
        inc("project", "delete", self.project)

    def init(self, name, member, start=False):
        self.cli(
            "init",
            IMAGE,
            name,
            "--vm",
            "--target",
            member,
            "-c",
            "vm.driver=k7d",
            "-c",
            "limits.memory=1GiB",
            "-d",
            "root,size=4200MiB",
            "--quiet",
        )
        self.owned.add(name)
        if start:
            self.start(name)

    def start(self, name):
        self.cli("start", name)
        self.ready(name)

    def ready(self, name):
        until(
            f"{name} guest agent",
            lambda: self.cli("exec", name, "--", "true", check=False).returncode == 0,
        )

    def info(self, name):
        items = json.loads(self.cli("list", "-f", "json").stdout)
        matches = [i for i in items if i["name"] == name]
        require(len(matches) == 1, f"expected one instance {name}: {matches}")
        return matches[0]

    def guest(self, name, *args):
        return self.cli("exec", name, "--", *args).stdout.strip()

    def seed(self, name):
        self.guest(
            name,
            "sh",
            "-c",
            'echo "$1" > /root/phase3-data && echo "$1" > /run/phase3-live && sync',
            "sh",
            self.project,
        )
        return self.guest(name, "cat", "/proc/sys/kernel/random/boot_id")

    def witness(self, name, boot, live):
        self.ready(name)
        require(
            self.guest(name, "cat", "/root/phase3-data") == self.project,
            "persistent witness differs",
        )
        actual_boot = self.guest(name, "cat", "/proc/sys/kernel/random/boot_id")
        require(
            (actual_boot == boot) == live,
            f"unexpected boot identity: before={boot} after={actual_boot}",
        )
        if live:
            require(
                self.guest(name, "cat", "/run/phase3-live") == self.project,
                "memory witness differs",
            )
        else:
            self.guest(name, "test", "!", "-e", "/run/phase3-live")

    def ownership(self, name, member, running=True):
        inst = self.info(name)
        require(
            inst["location"] == member,
            f"{name} is on {inst['location']} (expected {member})",
        )
        require(
            inst["status"].lower() == ("running" if running else "stopped"),
            f"{name} status={inst['status']}",
        )
        vols = json.loads(
            self.cli("storage", "volume", "list", POOL, "-f", "json").stdout
        )
        locations = [
            v["location"]
            for v in vols
            if v["type"] == "virtual-machine" and v["name"] == name
        ]
        require(locations == [member], f"expected one volume on {member}: {locations}")
        sid = inst["config"].get("volatile.k7d.sandbox_id", "")
        if sid:
            self.native_ownership(sid, member if running else None)
        return inst["config"]["volatile.uuid"]

    def native_ownership(self, sandbox, owner):
        require(sandbox, "missing sandbox identity")
        locations = [
            m
            for m in (A, B)
            for v in native(m, "list_vms")["vms"]
            if v["sandbox_id"] == sandbox
        ]
        require(
            locations == ([owner] if owner else []),
            f"native owners {locations}, expected {owner}",
        )

    def exclusive(self):
        # Member evacuation acts on all projects.
        foreign = [
            i
            for i in json.loads(inc("list", "--all-projects", "-f", "json").stdout)
            if i["project"] != self.project
        ]
        require(
            not foreign,
            f"exclusive empty lab required: {[(i['project'], i['name']) for i in foreign]}",
        )

    def restore(self, member):
        if members()[member]["status"].lower() == "evacuated":
            inc("cluster", "restore", member, "--force")
        until(
            f"{member} ONLINE", lambda: members()[member]["status"].lower() == "online"
        )


def expect_refused(result, *patterns):
    detail = result.stderr.strip() or result.stdout.strip()
    require(
        result.returncode != 0 and any(p in detail.lower() for p in patterns),
        f"expected refusal: {detail}",
    )
    print("REFUSAL", detail, flush=True)


def live_move(f):
    name = "move"
    f.init(name, A, start=True)
    boot = f.seed(name)
    identity = f.ownership(name, A)
    expect_refused(
        f.cli("move", name, "--target", B, check=False),
        "saved runtime state",
        "live migration",
    )
    f.witness(name, boot, live=True)
    require(f.ownership(name, A) == identity, "live refusal changed identity")
    f.cli("stop", name)
    f.cli("move", name, "--target", B)
    f.start(name)
    f.witness(name, boot, live=False)
    require(f.ownership(name, B) == identity, "cold move changed identity")
    print(
        f"OWNERSHIP live refusal kept {A} boot={boot}; cold move booted {B} with the original disk and UUID"
    )


def member_loss(f, name, boot):
    # A B-local timer resumes incusd even if the test client or cluster DB goes away.
    unit = "phase3-thaw-" + f.project
    service = "incus-k7d.service"
    sandbox = f.info(name)["config"]["volatile.k7d.sandbox_id"]
    release = ("systemctl", "kill", "--kill-who=main", "--signal=CONT", service)
    on(
        B,
        "systemd-run",
        "--quiet",
        "--collect",
        "--on-active=45s",
        "--timer-property=AccuracySec=1s",
        "--unit=" + unit,
        *release,
    )
    try:
        on(B, "systemctl", "kill", "--kill-who=main", "--signal=STOP", service)
        stalled = on(B, "timeout", "3s", "incus", "query", "/1.0", check=False)
        require(
            stalled.returncode == 124,
            f"B's API did not stall as expected: {stalled.returncode}",
        )
        f.native_ownership(sandbox, B)
        local_disk = f"/var/lib/incus/storage-pools/{POOL}/virtual-machines/{f.project}_{name}/root.img"
        on(B, "test", "-f", local_disk)
        on(A, "test", "!", "-e", local_disk)
        # Allow the cluster heartbeat threshold to expire. A two-member cluster can lose DB quorum.
        deadline = time.monotonic() + 30
        while True:
            view = run(
                "timeout", "5s", "incus", "cluster", "list", "-f", "json", check=False
            )
            if view.returncode:
                print(
                    f"LOSS peer cluster query unavailable rc={view.returncode} error={view.stderr.strip()}. "
                    "Direct native and volume inspection found B as sole owner."
                )
                break

            member_status = {
                m["server_name"]: m["status"] for m in json.loads(view.stdout)
            }
            if member_status[B].lower() != "online":
                print(
                    f"LOSS peer cluster view: {member_status}. Only B owns the native VM and disk."
                )
                break

            require(
                time.monotonic() < deadline,
                "peer continued to advertise the stalled B as online",
            )
            time.sleep(1)
    finally:
        on(B, *release)
        on(B, "systemctl", "stop", unit + ".timer", check=False)
    until(
        "B rejoin",
        lambda: (
            inc("query", f"/1.0?target={B}", check=False, timeout=10).returncode == 0
        ),
    )
    # Forwarded requests work before A receives B's next membership heartbeat.
    until("B online in A's cluster view", lambda: members()[B]["status"].lower() == "online")
    f.witness(name, boot, live=True)
    f.ownership(name, B)
    print(
        "REJOIN source boot ID, RAM, disk and single owner verified. Fault scope: inner daemon outage."
    )


def evacuation(f):
    f.exclusive()
    name = "evac"
    f.init(name, B, start=True)
    boot = f.seed(name)
    identity = f.ownership(name, B)
    member_loss(f, name, boot)
    try:
        result = inc(
            "cluster", "evacuate", B, "--action=live-migrate", "--force", check=False
        )
        expect_refused(result, "saved runtime state", "live migration")
        f.witness(name, boot, live=True)
        f.ownership(name, B)
        # Evacuating empty A makes it ineligible for placement without changing its services or storage.
        inc("cluster", "evacuate", A, "--force")
        try:
            result = inc(
                "cluster",
                "evacuate",
                B,
                "--action=live-migrate",
                "--force",
                check=False,
            )
            expect_refused(result, "couldn't find a cluster member for instance")
            f.witness(name, boot, live=True)
            f.ownership(name, B)
        finally:
            f.restore(A)
            f.restore(B)
        inc("cluster", "evacuate", B, "--force")
        f.ownership(name, B, running=False)
        print("DEFAULT evacuation stopped the instance on its original member")
        f.restore(B)
        if f.info(name)["status"].lower() == "stopped":
            f.start(name)
        f.witness(name, boot, live=False)
        boot = f.seed(name)
        # The explicit cold action transfers disks and boots the VM on A.
        inc("cluster", "evacuate", B, "--action=migrate", "--force")
        f.witness(name, boot, live=False)
        require(
            f.ownership(name, A) == identity, "evacuation changed instance identity"
        )
        f.cli("delete", "--force", name)
        f.owned.remove(name)
        print(
            "COLD evacuation transferred the volume, restarted the guest and preserved its disk witness"
        )
    finally:
        f.restore(B)


def distributed(f):
    f.init("left", A)
    f.init("right", B)
    prior = {m: native(m, "tree_list")["trees"] for m in (A, B)}
    ids = {n: f.ownership(n, m, running=False) for n, m in (("left", A), ("right", B))}
    result = f.cli(
        "fork-group", "prepare", "split", "left", "right", "--target", A, check=False
    )
    expect_refused(result, "on this member")
    for n, m in (("left", A), ("right", B)):
        require(
            ids[n] == f.ownership(n, m, running=False), f"{n} changed during refusal"
        )
        require(
            prior[m] == native(m, "tree_list")["trees"],
            f"{m} gained or lost a native tree",
        )
        require(
            not f.info(n)["config"].get("volatile.k7d.tree"),
            f"{n} unexpectedly joined a tree",
        )
    print(
        "DISTRIBUTED split-member prepare refused before capture; both source UUIDs, locations and trees preserved"
    )


def main():
    sys.stdout.reconfigure(line_buffering=True)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("cases", nargs="*", metavar="CASE")
    selected = parser.parse_args().cases or CASES
    for case in selected:
        if case not in CASES:
            parser.error(f"unknown case {case}; choose from {', '.join(CASES)}")
    preflight()
    functions = dict(zip(CASES, (live_move, evacuation, distributed)))
    for case in selected:
        print(f"CASE {case}", flush=True)
        start = time.monotonic()
        with Fixture() as f:
            functions[case](f)
        print(
            f"PASS {case} {time.monotonic() - start:.1f}s including fixture preparation and cleanup",
            flush=True,
        )


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, subprocess.SubprocessError) as err:
        print(f"FAIL cross-host: {err}", file=sys.stderr)
        sys.exit(1)
