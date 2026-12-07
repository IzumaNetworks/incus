#!/usr/bin/env bash
# Validate one k7d lab VM layer by layer. Runs as root inside the guest.
# Prints one `CHECK <name> PASS|FAIL <detail>` line per probe and exits
# non-zero if any probe failed. Each probe exercises the system: it creates a
# KVM VM, clones a file, calls an API or boots a guest.
#
#   verify.sh [peer-ip]   peer-ip: the other lab VM, for the cross-VM API probe
set -uo pipefail

PEER="${1:-}"
LAB=/var/lib/k7d-lab
SOCK=/run/k7d/k7d.sock
FAILED=0
pass() { echo "CHECK $1 PASS $2"; }
fail() { echo "CHECK $1 FAIL $2"; FAILED=1; }

# 1. CPU virtualization exposed to the guest.
n=$(grep -c -w -E 'svm|vmx' /proc/cpuinfo)
if ((n > 0)); then pass cpu-virt "svm/vmx on $n vCPUs"; else fail cpu-virt "no svm/vmx flag"; fi

# 2. /dev/kvm: KVM_GET_API_VERSION, KVM_CREATE_VM, KVM_CREATE_VCPU.
out=$(python3 - <<'EOF' 2>&1
import fcntl, os
fd = os.open("/dev/kvm", os.O_RDWR | os.O_CLOEXEC)
api = fcntl.ioctl(fd, 0xAE00, 0)           # KVM_GET_API_VERSION
vm = fcntl.ioctl(fd, 0xAE01, 0)            # KVM_CREATE_VM
vcpu = fcntl.ioctl(vm, 0xAE41, 0)          # KVM_CREATE_VCPU
print(f"api={api} vm_fd={vm} vcpu_fd={vcpu}")
EOF
)
if [[ $? -eq 0 && "$out" == api=12* ]]; then pass kvm-create-vm "$out"; else fail kvm-create-vm "$out"; fi

# 3. FICLONE on the data disk, then confirm the extents are shared.
src="$LAB/.ficlone-src-$$" dst="$LAB/.ficlone-dst-$$"
head -c 8M /dev/urandom >"$src"
out=$(python3 - "$src" "$dst" <<'EOF' 2>&1
import fcntl, sys
with open(sys.argv[1], "rb") as s, open(sys.argv[2], "wb") as d:
    fcntl.ioctl(d.fileno(), 0x40049409, s.fileno())   # FICLONE
print("ficlone ok")
EOF
)
rc=$?
shared=$(filefrag -v "$dst" 2>/dev/null | grep -c shared)
if [[ $rc -eq 0 ]] && cmp -s "$src" "$dst" && ((shared > 0)); then
    pass ficlone "$(stat -f -c %T "$LAB") $LAB: FICLONE ok, $shared shared extents, contents equal"
else
    fail ficlone "rc=$rc shared=$shared $out"
fi
rm -f "$src" "$dst"

# 4. k7d at the pinned commit: doctor and ping on the control socket.
want=$(cat /usr/local/share/k7d/COMMIT 2>/dev/null)
have=$(git -C "$LAB/src/k7d" rev-parse HEAD 2>/dev/null)
if [[ -n "$want" && "$want" == "$have" ]] && cmp -s "$LAB/src/k7d/target/release/k7d" /usr/local/bin/k7d; then
    pass k7d-commit "installed /usr/local/bin/k7d built from $have ($(git -C "$LAB/src/k7d" describe --tags --always 2>/dev/null))"
else
    fail k7d-commit "want=$want have=$have"
fi
out=$(k7d doctor 2>&1); rc=$?
if [[ $rc -eq 0 ]]; then pass k7d-doctor "$(echo "$out" | tr '\n' ';')"; else fail k7d-doctor "rc=$rc $(echo "$out" | tr '\n' ';')"; fi
if systemctl is-active --quiet k7d && systemctl is-enabled --quiet k7d; then
    pass k7d-systemd "k7d.service active+enabled"
else
    fail k7d-systemd "$(systemctl is-active k7d) $(systemctl is-enabled k7d)"
fi
out=$(python3 - "$SOCK" <<'EOF' 2>&1
import json, socket, sys
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.settimeout(5)
s.connect(sys.argv[1])
s.sendall(b'{"op":"ping"}\n')
buf = b""
while not buf.endswith(b"\n"):
    chunk = s.recv(4096)
    if not chunk:
        break
    buf += chunk
print(buf.decode().strip())
EOF
)
if [[ $? -eq 0 && "$out" == *'"status":"pong"'* ]]; then pass k7d-ping "$SOCK -> $out"; else fail k7d-ping "$out"; fi

# 5. Inner Incus API: local socket, HTTPS listener, peer reachability.
out=$(incus query /1.0 2>&1 </dev/null | python3 -c 'import json,sys; d=json.load(sys.stdin); e=d["environment"]; print(e["server_version"], e["server_name"], d["auth"])' 2>&1)
if [[ $? -eq 0 ]]; then pass incus-api "unix socket: $out"; else fail incus-api "$out"; fi
https="$(incus config get core.https_address </dev/null)"
https="${https:-$(incus config get cluster.https_address </dev/null)}"
https="${https:-127.0.0.1:8443}"
out=$(curl -sk --max-time 5 "https://${https}/1.0" | python3 -c 'import json,sys; print(json.load(sys.stdin)["metadata"]["auth"])' 2>&1)
if [[ "$out" == untrusted ]]; then pass incus-https "https://${https}/1.0 answers (auth=$out)"; else fail incus-https "${https}: $out"; fi
if [[ -n "$PEER" ]]; then
    out=$(curl -sk --max-time 5 "https://$PEER:8443/1.0" | python3 -c 'import json,sys; print(json.load(sys.stdin)["metadata"]["auth"])' 2>&1)
    if [[ "$out" == untrusted ]]; then pass incus-peer "https://$PEER:8443/1.0 answers"; else fail incus-peer "$PEER: $out"; fi
fi

# 6. Boot a hardware-accelerated inner VM, prove KVM, delete it.
# A clustered member pins the VM to itself, so the probe checks this VM's KVM.
name="t-verify-$$"
target=()
if [[ "$(incus query /1.0 </dev/null | python3 -c 'import json,sys; print(json.load(sys.stdin)["environment"]["server_clustered"])')" == True ]]; then
    target=(--target "$(hostname)")
fi
if launch_out=$(incus launch images:alpine/edge "$name" --vm "${target[@]}" -c limits.cpu=1 -c limits.memory=512MiB -c security.secureboot=false 2>&1 </dev/null); then
    for _ in $(seq 1 60); do
        incus exec "$name" -- true 2>/dev/null </dev/null && break
        sleep 2
    done
    state=$(incus list "$name" -f csv -c s </dev/null)
    pid=$(incus info "$name" </dev/null | awk '/^PID:/ {print $2}')
    accel=$(grep -o -E 'accel = "kvm"' /run/incus/"$name"/qemu.conf 2>/dev/null | head -1)
    kvmfd=$(ls -l /proc/"$pid"/fd 2>/dev/null | grep -c 'anon_inode:kvm-vcpu:')
    hv=$(incus exec "$name" -- sh -c 'dmesg | grep -i -m1 "hypervisor detected"' 2>/dev/null </dev/null)
    if [[ "$state" == RUNNING && -n "$accel" && "$kvmfd" -gt 0 ]]; then
        pass inner-vm "$name RUNNING, qemu pid $pid qemu.conf $accel, $kvmfd kvm-vcpu fds, guest: ${hv:-agent ok}"
    else
        fail inner-vm "state=$state accel=$accel kvm-vcpu-fds=$kvmfd"
    fi
    incus delete -f "$name" >/dev/null 2>&1 </dev/null
else
    incus delete -f "$name" >/dev/null 2>&1 </dev/null
    fail inner-vm "incus launch failed: $(printf '%s\n' "$launch_out" | tr '\r' '\n' | tail -1)"
fi

exit $FAILED
