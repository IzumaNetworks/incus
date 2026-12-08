#!/usr/bin/env python3
"""Exercise Incus group forks against a disposable project on the nested lab member."""

# TESTMASTER: id=k7d-lab.phase3-topology tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-checkpoint tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-preflight tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-partial tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-restart tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-delete-retry tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-race tier=standard parallel=no

import argparse
import json
import os
import secrets
import socket
import subprocess
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from pathlib import Path
from urllib.parse import urlencode


def run(*args, check=True, env=None):
    result = subprocess.run(
        args, capture_output=True, text=True, timeout=110, env=env, check=False
    )
    if check and result.returncode:
        raise RuntimeError(f"{args[0]} {args[1]} failed: {result.stderr.strip()}")
    return result


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def native(op, **params):
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as sock:
        sock.settimeout(10)
        sock.connect("/run/k7d/k7d.sock")
        sock.sendall(json.dumps(dict(op=op, **params)).encode() + b"\n")
        with sock.makefile("rb") as reply:
            response = json.loads(reply.readline())
    require(response["status"] != "error", str(response))
    return response


class Fixture:
    def __init__(self, member):
        self.member = member
        self.project = "k7d-acc-g-" + secrets.token_hex(4)
        self.sources = ["node-a", "node-b", "node-c"]
        self.children = ["copy-a", "copy-b", "copy-c"]
        self.fault_dir = (
            Path(os.environ.get("INCUS_DIR", "/var/lib/incus")) / "k7d/fault"
        )
        self.faults = set()

    def incus(self, *args, check=True):
        return run("incus", "--project", self.project, *args, check=check)

    def group(self, *args, check=True):
        return self.incus("fork-group", "--target", self.member, *args, check=check)

    def fork(self, check=True):
        return self.group("fork", "source", "copy", *self.children, check=check)

    def exec(self, name, *args):
        return self.incus(
            "exec", name, "--mode=non-interactive", "--", *args
        ).stdout.strip()

    def inventory(self):
        instances = sorted(self.incus("list", "-fcsv", "-cn").stdout.splitlines())
        volumes = sorted(
            self.incus(
                "storage", "volume", "list", "lab", "-fcsv", "-cnt"
            ).stdout.splitlines()
        )
        trees = native("tree_list")["trees"]
        tree_nodes = {
            t["tree_id"]: sorted(
                native("tree_nodes", tree_id=t["tree_id"])["live_guest_cids"]
            )
            for t in trees
        }
        links = sorted(p.name for p in Path("/sys/class/net").glob("k7*"))
        tree_root = Path(os.environ.get("K7D_TREE_ROOT", "/var/lib/k7d/trees"))
        tree_dirs = sorted(p.name for p in tree_root.glob("*") if p.is_dir())
        pool = (
            Path(os.environ.get("INCUS_DIR", "/var/lib/incus"))
            / "storage-pools/lab/virtual-machines"
        )
        fork_dirs = sorted(
            str(p.relative_to(pool))
            for p in pool.glob(f"{self.project}_*/.k7d-blk-fork-*")
        )
        return instances, volumes, tree_nodes, links, tree_dirs, fork_dirs

    def prepare(self):
        self.original = self.inventory()
        for name in self.sources:
            self.incus(
                "init",
                os.environ.get("K7D_GROUP_IMAGE", "ubuntu-24.04-k7d-s"),
                name,
                "--target",
                self.member,
                "--vm",
                "-c",
                "vm.driver=k7d",
                "-c",
                "limits.memory=1GiB",
                "-d",
                "root,size=4200MiB",
            )
        self.group("prepare", "source", *self.sources)
        for name in self.sources:
            self.exec(
                name,
                "sh",
                "-ec",
                "cat /proc/sys/kernel/random/boot_id > /dev/shm/p3-origin; echo 0 > /dev/shm/p3-seq",
            )
        self.source_ids = {
            n: self.exec(n, "cat", "/dev/shm/p3-origin") for n in self.sources
        }
        require(
            len(set(self.source_ids.values())) == 3, "source boot IDs must be distinct"
        )
        self.baseline = self.inventory()

    def source_ok(self):
        for name, boot_id in self.source_ids.items():
            require(
                self.exec(name, "cat", "/proc/sys/kernel/random/boot_id") == boot_id,
                f"{name} rebooted",
            )
            require(
                self.exec(name, "cat", "/dev/shm/p3-origin") == boot_id,
                f"{name} lost live state",
            )

    def check_inventory(self, baseline):
        current = self.inventory()
        for resource, before, after in zip(
            (
                "instances",
                "volumes",
                "tree nodes",
                "links",
                "tree directories",
                "disk clone directories",
            ),
            baseline,
            current,
            strict=True,
        ):
            require(
                before == after, f"{resource} changed: before={before}, after={after}"
            )

    def no_children(self):
        self.check_inventory(self.baseline)
        self.source_ok()

    def child_ok(self):
        require(
            self.inventory()[0] == sorted(self.sources + self.children),
            "unexpected group membership",
        )
        for source, child in zip(self.sources, self.children):
            require(
                self.exec(child, "cat", "/dev/shm/p3-origin")
                == self.source_ids[source],
                f"wrong source for {child}",
            )

    def wait_ready(self):
        run("incus", "admin", "waitready", "--timeout=60")

    def fault(self, name):
        self.fault_dir.mkdir(parents=True, exist_ok=True)
        path = self.fault_dir / name
        with path.open("x"):
            pass
        self.faults.add(path)
        return path

    def interrupted(self, hook, action):
        marker = self.fault(hook)
        result = action(check=False)
        require(result.returncode != 0, f"{hook} did not interrupt the operation")
        self.wait_ready()
        require(not marker.exists(), f"daemon did not consume {hook}")

    def cleanup(self):
        for path in self.faults:
            path.unlink(missing_ok=True)
        self.wait_ready()
        for group in ("copy", "source"):
            self.group("delete", group, check=False)
        for name in self.incus("list", "-fcsv", "-cn").stdout.splitlines():
            self.incus("delete", "--force", name)
        if hasattr(self, "original"):
            self.check_inventory(self.original)
        run("incus", "project", "delete", self.project)


def topology(f):
    req = {"action": "fork", "source": "source", "name": "copy", "children": f.children}
    path = "/1.0/instance-groups?" + urlencode(
        {"project": f.project, "target": f.member}
    )
    run("incus", "query", "-X", "POST", "--wait", "-d", json.dumps(req), path)
    f.child_ok()
    for index, (source, child) in enumerate(zip(f.sources, f.children)):
        expected = f"10.200.0.{2 + index}/24"
        require(
            expected in f.exec(child, "ip", "-o", "-4", "addr", "show", "eth0"),
            f"{child} IP",
        )
        require(
            expected in f.exec(source, "ip", "-o", "-4", "addr", "show", "eth0"),
            f"{source} IP",
        )
        f.exec(child, "sh", "-ec", "echo child > /root/p3-local")
        f.exec(source, "test", "!", "-e", "/root/p3-local")
    inventory = f.inventory()
    require(
        len(set(inventory[3]) - set(f.baseline[3])) >= 1, "no child network devices"
    )
    details = json.loads(f.incus("list", "-fjson").stdout)
    require(
        len({item["config"]["volatile.uuid"] for item in details}) == 6,
        "duplicate instance identity",
    )
    require(
        len(inventory[1]) == len(f.baseline[1]) + 3,
        "expected three distinct child volumes",
    )
    f.group("delete", "copy")
    f.no_children()


def checkpoint(f):
    # Only the host writes, in source order. Children inherit a prefix of
    # these writes at the cut and have no writers after the fork.
    stop = threading.Event()
    started = threading.Event()

    def mutate():
        seq = 0
        while not stop.is_set():
            seq += 1
            for source in f.sources:
                f.exec(
                    source,
                    "sh",
                    "-ec",
                    'echo "$1" > /dev/shm/p3-next; mv /dev/shm/p3-next /dev/shm/p3-seq',
                    "sh",
                    str(seq),
                )
            started.set()

    with ThreadPoolExecutor(max_workers=1) as pool:
        writer = pool.submit(mutate)
        try:
            require(started.wait(15), "ordered writer did not start")
            f.fork()
        finally:
            stop.set()
            writer.result()
    f.child_ok()
    seqs = [int(f.exec(n, "cat", "/dev/shm/p3-seq")) for n in f.children]
    require(
        seqs[0] >= seqs[1] >= seqs[2] > 0 and seqs[0] - seqs[2] <= 1,
        f"invalid checkpoint cut {seqs}",
    )
    f.group("delete", "copy")
    f.no_children()


@contextmanager
def client_listener():
    address = run("incus", "config", "get", "core.https_address").stdout.strip()
    if address:
        yield
        return

    run("incus", "config", "set", "core.https_address=127.0.0.1:8443")
    try:
        yield
    finally:
        run("incus", "config", "unset", "core.https_address")


def preflight(f):
    for args in [
        ("prepare", "bad", f.sources[0], f.sources[0]),
        ("fork", "missing", "copy", *f.children),
        ("fork", "source", "copy", f.sources[0], *f.children[1:]),
        ("fork", "source", "copy", f.children[0], f.children[0], f.children[2]),
        ("fork", "source", "copy", f.children[0]),
    ]:
        require(
            f.group(*args, check=False).returncode != 0, f"unexpectedly accepted {args}"
        )
    run("incus", "project", "set", f.project, "limits.instances=5")
    try:
        require(f.fork(check=False).returncode != 0, "batch exceeded project limit")
    finally:
        run("incus", "project", "unset", f.project, "limits.instances")
    # A certificate restricted to default cannot operate on this project.
    with client_listener(), tempfile.TemporaryDirectory() as directory:
        env = {**os.environ, "INCUS_CONF": directory}
        token = run(
            "incus",
            "config",
            "trust",
            "add",
            f.project,
            "--restricted",
            "--projects",
            "default",
            "-q",
        ).stdout.strip()
        try:
            run(
                "incus",
                "remote",
                "add",
                "test",
                token,
                "--accept-certificate",
                "-q",
                env=env,
            )
            run(
                "incus",
                "--project",
                "default",
                "list",
                "test:",
                "-fcsv",
                "-cn",
                env=env,
            )
            denied = run(
                "incus",
                "--project",
                f.project,
                "fork-group",
                "fork",
                "test:source",
                "copy",
                *f.children,
                "--target",
                f.member,
                check=False,
                env=env,
            )
            require(
                denied.returncode != 0,
                "restricted client forked a group outside its project",
            )
        finally:
            for line in run(
                "incus", "config", "trust", "list", "-fcsv", "-cnf"
            ).stdout.splitlines():
                name, fingerprint = line.split(",", 1)
                if name == f.project:
                    run("incus", "config", "trust", "remove", fingerprint)
    f.no_children()


def partial(f):
    for hook in ("group-after-native", "group-after-register"):
        f.interrupted(hook, f.fork)
        f.no_children()
        f.fork()
        f.child_ok()
        f.group("delete", "copy")
        f.no_children()


def restart(f):
    f.fork()
    run("systemctl", "restart", "incus-k7d.service")
    f.wait_ready()
    f.child_ok()
    f.source_ok()
    f.group("delete", "copy")
    f.no_children()


def delete_retry(f):
    f.fork()
    f.interrupted(
        "group-after-delete", lambda check: f.group("delete", "copy", check=check)
    )
    # Recovery can already finish the delete. Exercise the retry either way.
    retry = f.group("delete", "copy", check=False)
    if retry.returncode:
        require(
            any(
                x in retry.stderr.lower()
                for x in ("not found", "no such", "does not exist", "doesn't exist")
            ),
            retry.stderr,
        )
    f.no_children()
    f.fork()
    f.child_ok()
    f.group("delete", "copy")
    f.no_children()


def race(f):
    with ThreadPoolExecutor(max_workers=2) as pool:
        results = list(pool.map(lambda _: f.fork(check=False), range(2)))
    require(
        sum(result.returncode == 0 for result in results) == 1,
        "two concurrent forks must produce one owner",
    )
    f.child_ok()
    f.group("delete", "copy")
    f.no_children()


CASES = {
    "phase3-topology": topology,
    "phase3-checkpoint": checkpoint,
    "phase3-preflight": preflight,
    "phase3-partial": partial,
    "phase3-restart": restart,
    "phase3-delete-retry": delete_retry,
    "phase3-race": race,
}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("cases", nargs="*")
    args = parser.parse_args()
    for case in args.cases:
        if case not in CASES:
            parser.error(f"unknown case {case}")
    server = json.loads(run("incus", "query", "/1.0").stdout)
    member = os.environ.get("K7D_EXPECT_SERVER", "k7d-lab-a")
    require(
        server["environment"]["server_name"] == member and member == "k7d-lab-a",
        "group failure tests require nested lab member A",
    )
    require(
        "instance_group_fork" in server["api_extensions"], "branch daemon is required"
    )
    fixture = Fixture(member)
    run(
        "incus",
        "project",
        "create",
        fixture.project,
        "-c",
        "features.images=false",
        "-c",
        "features.profiles=false",
    )
    try:
        print(f"FIXTURE preparing {fixture.project} on {member}", flush=True)
        fixture.prepare()
        for case in args.cases or CASES:
            start = time.monotonic()
            CASES[case](fixture)
            duration = time.monotonic() - start
            require(duration <= 120, f"{case} took {duration:.1f}s")
            print(f"PASS {case} {duration:.1f}s", flush=True)
    finally:
        fixture.cleanup()


if __name__ == "__main__":
    main()
