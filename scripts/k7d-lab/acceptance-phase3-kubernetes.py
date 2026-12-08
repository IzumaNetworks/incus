#!/usr/bin/env python3
"""Exercise a three-node Kubernetes fork inside the nested Incus member.

Run with no arguments for all cases and automatic teardown. For reusable setup,
supply --project k7d-acc-kube-<suffix> to prepare, run [case ...], and cleanup.
"""

# TESTMASTER: id=k7d-lab.phase3-kube-ready tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-isolation tier=standard parallel=no
# TESTMASTER: id=k7d-lab.phase3-source-survives tier=fast parallel=no

import argparse
import json
import os
import re
import secrets
import shlex
import subprocess
import sys
import time
import uuid

CASES = ("phase3-kube-ready", "phase3-isolation", "phase3-source-survives")
SOURCE = ("server", "worker1", "worker2")
CHILD = tuple("child-" + n for n in SOURCE)
MARKER = "user.k7d-kubernetes-fixture"
PIN = "v1.32.5+k3s1"
POOL = os.environ.get("POOL", "lab")
MEMBER = os.environ.get("K7D_EXPECT_SERVER", "k7d-lab-a")


def evidence(event, **facts):
    print(
        "EVIDENCE", json.dumps(dict(event=event, **facts), sort_keys=True), flush=True
    )


def require(condition, detail):
    if not condition:
        raise RuntimeError(detail)


def command(*args, stdin=None, timeout=100, check=True):
    result = subprocess.run(
        ["incus", "--force-local", *args],
        text=True,
        input=stdin or "",
        capture_output=True,
        check=False,
        timeout=timeout,
    )
    if check:
        require(
            result.returncode == 0,
            f"incus {shlex.join(args)} exited {result.returncode}: "
            f"{result.stderr.strip() or result.stdout.strip()}",
        )
    return result


def wait_for(description, probe, seconds):
    deadline = time.monotonic() + seconds
    last = ""
    while time.monotonic() < deadline:
        try:
            value = probe()
            if value:
                return value
        except (RuntimeError, subprocess.TimeoutExpired) as err:
            last = str(err)
        time.sleep(1)
    raise RuntimeError(f"Timed out waiting for {description}: {last}")


class Fixture:
    def __init__(self, project):
        self.project = project
        require(
            re.fullmatch(r"k7d-acc-kube-[a-z0-9-]+", project),
            "Invalid fixture project name",
        )

    def incus(self, *args, **kwargs):
        return command("--project", self.project, *args, **kwargs)

    def guest(self, name, *args, **kwargs):
        return self.incus(
            "exec", name, "--mode=non-interactive", "--", *args, **kwargs
        ).stdout.strip()

    def kube(self, server, *args):
        return self.guest(
            server, "k3s", "kubectl", "--request-timeout=6s", *args, timeout=12
        )

    def projects(self):
        return {
            p["name"]: p
            for p in json.loads(command("project", "list", "-f", "json").stdout)
        }

    def owned(self):
        current = self.projects().get(self.project)
        if current:
            require(
                current["config"].get(MARKER) == self.project,
                "Fixture project owner mismatch",
            )
        return current is not None

    def group(self, action, *names, **kwargs):
        return self.incus("fork-group", action, "--target", MEMBER, *names, **kwargs)

    def delete_group(self, name):
        result = self.group("delete", name, check=False)
        missing = f'Instance group "{name}" was not found on this member'
        require(
            result.returncode == 0 or missing in result.stderr, result.stderr.strip()
        )

    def prepare(self):
        if self.owned():
            if (
                command(
                    "project", "get", self.project, "user.k7d-kubernetes-ready"
                ).stdout.strip()
                == "true"
            ):
                self.check_nodes(SOURCE[0])
                return
            self.cleanup()
        command(
            "project",
            "create",
            self.project,
            "-c",
            "features.images=false",
            "-c",
            "features.profiles=false",
            "-c",
            f"{MARKER}={self.project}",
        )
        for name in SOURCE:
            self.incus(
                "init",
                "ubuntu-24.04-k7d",
                name,
                "--vm",
                "--target",
                MEMBER,
                "-c",
                "vm.driver=k7d",
                "-c",
                "limits.memory=2GiB",
                "-c",
                "limits.cpu=2",
                "-d",
                "root,size=20GiB",
            )
        self.group("prepare", "source", *SOURCE)

        self.configure_kubernetes()
        command("project", "set", self.project, "user.k7d-kubernetes-ready=true")

    def configure_kubernetes(self):
        token = secrets.token_hex(24)
        for idx, name in enumerate(SOURCE):
            ip = f"10.200.0.{idx + 2}"
            wait_for(
                f"{name} agent",
                lambda name=name: self.guest(name, "true", timeout=5) == "",
                60,
            )
            require(
                PIN in self.guest(name, "k3s", "--version"),
                f"{name} has unexpected K3s version",
            )
            require(
                f"{ip}/24"
                in self.guest(name, "ip", "-4", "addr", "show", "dev", "eth0"),
                f"{name} lacks {ip}/24",
            )
            self.guest(
                name,
                "sh",
                "-ec",
                "test -s /var/lib/rancher/k3s/agent/images/k3s-airgap-images-amd64.tar.zst; "
                'test -e /dev/kmsg; hostname "$1"; echo "$1" > /etc/hostname; '
                "install -d -m700 /etc/rancher/k3s; umask 077; cat >/etc/rancher/k3s/config.yaml",
                "setup",
                name,
                stdin=self.k3s_config(name, ip, token, idx == 0),
            )
            unit = "k3s" if idx == 0 else "k3s-agent"
            self.guest(name, "systemctl", "start", "--no-block", unit)
            if idx == 0:
                wait_for(
                    "source API",
                    lambda name=name: self.kube(name, "get", "--raw=/readyz") == "ok",
                    300,
                )
        wait_for("three Ready source nodes", lambda: self.check_nodes(SOURCE[0]), 300)
        wait_for("all three source node leases", lambda: self.leases(SOURCE[0]), 60)
        print(f"FIXTURE {self.project} {PIN} three Ready nodes on {MEMBER}", flush=True)

    @staticmethod
    def k3s_config(name, ip, token, server):
        config = f"token: {token}\nnode-name: {name}\nnode-ip: {ip}\n"
        if server:
            return config + (
                f"advertise-address: {ip}\ntls-san: [{ip}]\ncluster-cidr: 10.244.0.0/16\n"
                "service-cidr: 10.245.0.0/16\ncluster-dns: 10.245.0.10\n"
            )
        return config + "server: https://10.200.0.2:6443\n"

    def check_nodes(self, server):
        items = json.loads(self.kube(server, "get", "nodes", "-o", "json"))["items"]
        ready = {
            n["metadata"]["name"]
            for n in items
            if any(
                c["type"] == "Ready" and c["status"] == "True"
                for c in n["status"]["conditions"]
            )
        }
        require(
            ready == set(SOURCE) and len(items) == 3,
            f"{server} Ready nodes {sorted(ready)}",
        )
        return True

    def leases(self, server):
        items = json.loads(
            self.kube(server, "-n", "kube-node-lease", "get", "leases", "-o", "json")
        )["items"]
        times = {n["metadata"]["name"]: n["spec"]["renewTime"] for n in items}
        require(set(times) == set(SOURCE), f"{server} leases {sorted(times)}")
        return times

    def value(self, server, name):
        return self.kube(
            server, "get", "configmap", name, "-o", "jsonpath={.data.value}"
        )

    def instances(self):
        return {
            n["name"]: n for n in json.loads(self.incus("list", "-f", "json").stdout)
        }

    def cleanup(self):
        if not self.owned():
            return
        self.delete_group("child")
        self.delete_group("source")
        for name in self.instances():
            require(name in SOURCE, f"Unexpected instance {name} in owned project")
            self.incus("delete", name, "--force")
        command("project", "delete", self.project)

    def check_network(self, nonce):
        # Both server VMs have the same guest address. Each worker must see
        # only its own server, including when the child has no listener.
        address = "10.200.0.2"
        port = "18080"
        unit = f"phase3-http-{nonce}"
        directory = f"/run/{unit}"
        curl = [
            "curl",
            "--noproxy",
            "*",
            "--silent",
            "--show-error",
            "--fail",
            "--max-time",
            "3",
            f"http://{address}:{port}/marker",
        ]
        running = []
        try:
            for endpoint in (SOURCE[0], CHILD[0]):
                self.guest(
                    endpoint,
                    "sh",
                    "-ec",
                    'mkdir -m700 "$1"; printf %s "$2" >"$1/marker"',
                    "write",
                    directory,
                    nonce + endpoint,
                )
                self.guest(
                    endpoint,
                    "systemd-run",
                    "--quiet",
                    "--collect",
                    "--unit",
                    unit,
                    "--property=RuntimeMaxSec=90",
                    "python3",
                    "-m",
                    "http.server",
                    port,
                    "--bind",
                    address,
                    "--directory",
                    directory,
                )
                running.append(endpoint)
            for worker, server in ((SOURCE[1], SOURCE[0]), (CHILD[1], CHILD[0])):
                wait_for(
                    f"{worker} to reach its own marker",
                    lambda worker=worker, server=server: (
                        self.guest(worker, *curl) == nonce + server
                    ),
                    12,
                )
            self.guest(CHILD[0], "systemctl", "stop", unit)
            running.remove(CHILD[0])
            # curl exit 7 (refused) or 28 (timeout) is a network-level refusal.
            result = self.incus("exec", CHILD[1], "--", *curl, check=False)
            require(
                result.returncode in (7, 28),
                f"Child reached unexpected service: {result.stdout}",
            )
            require(
                self.guest(SOURCE[1], *curl) == nonce + SOURCE[0],
                "Source listener disappeared",
            )
            evidence(
                "isolated-networks",
                address=address,
                port=port,
                source_worker=SOURCE[1],
                child_worker=CHILD[1],
                child_refusal=result.returncode,
            )
        finally:
            for endpoint in running:
                self.guest(endpoint, "systemctl", "stop", unit)
            for endpoint in (SOURCE[0], CHILD[0]):
                self.guest(
                    endpoint,
                    "sh",
                    "-ec",
                    'rm -f "$1/marker"; rmdir --ignore-fail-on-non-empty "$1" 2>/dev/null || test ! -d "$1"',
                    "cleanup",
                    directory,
                )

    def run(self, cases):
        server, copy = SOURCE[0], CHILD[0]
        self.check_nodes(server)
        nonce = uuid.uuid4().hex
        obj = "fork-" + nonce[:10]
        self.kube(server, "create", "configmap", obj, "--from-literal=value=" + nonce)
        forked = False
        try:
            for name in SOURCE:
                self.guest(
                    name,
                    "sh",
                    "-ec",
                    'printf %s "$1" >/run/phase3-witness',
                    "write",
                    nonce + name,
                )
            self.group("fork", "source", "child", *CHILD)
            forked = True
            for name in CHILD:
                wait_for(
                    name + " agent",
                    lambda name=name: self.guest(name, "true", timeout=4) == "",
                    30,
                )
            instances = self.instances()
            require(set(instances) == {*SOURCE, *CHILD}, "Incomplete fork inventory")
            evidence(
                "fork",
                project=self.project,
                instances={n: v["location"] for n, v in instances.items()},
                pre_fork_configmap=obj,
            )
            for case in cases:
                t = time.monotonic()
                if case == "phase3-kube-ready":
                    require(
                        self.value(copy, obj) == nonce,
                        "Child lacks the pre-fork ConfigMap",
                    )
                    for parent, child in zip(SOURCE, CHILD):
                        require(
                            self.guest(child, "cat", "/run/phase3-witness")
                            == nonce + parent,
                            f"{child} lost its source RAM witness",
                        )
                    for endpoint in (server, copy):
                        before = self.leases(endpoint)

                        def renewed(endpoint=endpoint, before=before):
                            after = self.leases(endpoint)
                            if all(after[n] > before[n] for n in SOURCE):
                                return after
                            return None

                        after = wait_for(
                            f"all node leases to advance on {endpoint}", renewed, 45
                        )
                        self.check_nodes(endpoint)
                        evidence(
                            "ready",
                            api_vm=endpoint,
                            ready=SOURCE,
                            before=before,
                            after=after,
                        )
                elif case == "phase3-isolation":
                    for endpoint, side in [(server, "source"), (copy, "child")]:
                        patch = json.dumps({"data": {"value": nonce + side}})
                        self.kube(
                            endpoint,
                            "patch",
                            "configmap",
                            obj,
                            "--type=merge",
                            "-p",
                            patch,
                        )
                    values = {
                        endpoint: self.value(endpoint, obj)
                        for endpoint in (server, copy)
                    }
                    evidence("configmap", name=obj, values=values)
                    require(
                        values[server] == nonce + "source"
                        and values[copy] == nonce + "child",
                        "The two API endpoints shared a ConfigMap write",
                    )
                    for name in (*SOURCE, *CHILD):
                        self.guest(
                            name,
                            "sh",
                            "-ec",
                            'echo "$1" >/var/tmp/phase3-role; sync -f /var/tmp',
                            "write",
                            name,
                        )
                    for name in (*SOURCE, *CHILD):
                        require(
                            self.guest(name, "cat", "/var/tmp/phase3-role") == name,
                            name + " shares another root disk",
                        )
                    self.check_network(nonce)
                else:
                    before = self.value(server, obj)
                    self.group("delete", "child")
                    forked = False
                    self.check_nodes(server)
                    require(
                        set(self.instances()) == set(SOURCE),
                        "Child instance records survived deletion",
                    )
                    volumes = json.loads(
                        self.incus(
                            "storage", "volume", "list", POOL, "-f", "json"
                        ).stdout
                    )
                    vm_names = {
                        v["name"] for v in volumes if v["type"] == "virtual-machine"
                    }
                    require(
                        vm_names == set(SOURCE),
                        f"Volume inventory after child deletion: {vm_names}",
                    )
                    require(
                        self.value(server, obj) == before,
                        "Source ConfigMap changed during delete",
                    )
                    for name in SOURCE:
                        require(
                            self.guest(name, "cat", "/run/phase3-witness")
                            == nonce + name,
                            f"{name} lost live state",
                        )
                    evidence(
                        "child-deleted",
                        ready=SOURCE,
                        volumes=sorted(vm_names),
                        source_value=before,
                    )
                elapsed = time.monotonic() - t
                require(elapsed <= 120, f"{case} exceeded 120s")
                print(f"PASS {case} {elapsed:.1f}s project={self.project}", flush=True)
        finally:
            if forked:
                self.delete_group("child")
            self.kube(server, "delete", "configmap", obj, "--ignore-not-found")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--project", default=os.environ.get("K7D_KUBE_PROJECT"))
    parser.add_argument(
        "action", nargs="?", choices=("run", "prepare", "cleanup"), default="run"
    )
    parser.add_argument("cases", nargs="*", metavar="CASE")
    args = parser.parse_args()
    require(args.action == "run" or not args.cases, "Only run accepts case IDs")
    require(set(args.cases) <= set(CASES), "Unknown case ID")
    require(
        args.project or args.action == "run",
        "Supply --project for persistent setup or cleanup",
    )
    info = json.loads(command("query", "/1.0").stdout)
    require(
        info["auth"] == "trusted" and info["environment"]["server_name"] == MEMBER,
        f"Expected trusted inner Incus member {MEMBER}",
    )
    require(
        "instance_group_fork" in info["api_extensions"],
        "The inner daemon must support group fork",
    )
    f = Fixture(args.project or "k7d-acc-kube-" + uuid.uuid4().hex[:10])
    if args.action == "cleanup":
        f.cleanup()
    else:
        try:
            f.prepare()
            if args.action == "run":
                f.run([c for c in CASES if not args.cases or c in args.cases])
        finally:
            if not args.project:
                f.cleanup()


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, subprocess.TimeoutExpired) as problem:
        sys.exit(f"FAIL phase3 Kubernetes acceptance: {problem}")
