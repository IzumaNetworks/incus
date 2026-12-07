#!/usr/bin/env bash
# Check that a k7d lab VM holds only its owned baseline after the acceptance
# suites ran: no instances, no k7d VMs, no k7d bridges or taps, no suite
# objects (k7d-acc-*, t-verify-*), no pending fork records or incoming
# transfer markers. Runs as root inside the lab VM. Prints one
# `CHECK <name> PASS|FAIL <detail>` line per probe; exits 1 when any failed.
set -uo pipefail

FAILED=0
pass() { echo "CHECK $1 PASS $2"; }
fail() { echo "CHECK $1 FAIL $2"; FAILED=1; }
me="$(hostname)"

n="$(incus list --all-projects -f csv -c nL </dev/null | awk -F, -v me="${me}" '$2 == me' | wc -l)"
if [[ "${n}" -eq 0 ]]; then pass instances "none on ${me}"; else fail instances "${n} on ${me}: $(incus list --all-projects -f csv -c nL </dev/null | awk -F, -v me="${me}" '$2 == me {print $1}' | paste -sd' ' -)"; fi

vms="$(python3 -c '
import json, socket
s = socket.socket(socket.AF_UNIX); s.connect("/run/k7d/k7d.sock")
s.sendall(b"{\"op\":\"list_vms\"}\n")
buf = b""
while not buf.endswith(b"\n"):
    c = s.recv(65536)
    if not c: break
    buf += c
print(len(json.loads(buf)["vms"]))' 2>&1 </dev/null)"
if [[ "${vms}" == 0 ]]; then pass k7d-vms "list_vms empty"; else fail k7d-vms "list_vms: ${vms}"; fi

links="$(ip -br link | awk '$1 ~ /^k7-/ {print $1}' | paste -sd' ' -)"
if [[ -z "${links}" ]]; then pass k7d-links "no k7-* bridges or taps"; else fail k7d-links "${links}"; fi

objs="$( { incus profile list -f csv -c n </dev/null; incus project list -f csv -c n </dev/null; incus image alias list -f csv </dev/null | cut -d, -f1; incus config trust list -f csv -c n </dev/null; } | grep -E '^(k7d-acc-|t-verify-)' | paste -sd' ' -)"
if [[ -z "${objs}" ]]; then pass suite-objects "no k7d-acc-* or t-verify-* profiles, projects, images or trust entries"; else fail suite-objects "${objs}"; fi

pending="$(find /var/lib/incus/k7d/forks /var/lib/incus/storage-incoming -mindepth 1 2>/dev/null | wc -l)"
if [[ "${pending}" -eq 0 ]]; then pass pending-records "no fork records or incoming markers"; else fail pending-records "${pending} entries under /var/lib/incus/k7d/forks or storage-incoming"; fi

vols="$(incus storage volume list lab --target "${me}" -f csv -c tn </dev/null 2>/dev/null || incus storage volume list lab -f csv -c tn </dev/null)"
stray="$(printf '%s\n' "${vols}" | awk -F, '$1 ~ /^(virtual-machine|container)/ {print $2}' | paste -sd' ' -)"
if [[ -z "${stray}" ]]; then pass instance-volumes "no instance volumes in pool lab"; else fail instance-volumes "${stray}"; fi

exit "${FAILED}"
