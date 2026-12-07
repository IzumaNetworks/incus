#!/bin/bash
# Phase 2 acceptance suite for the k7d VM driver (guest streams, files,
# configuration and devices), run as root inside lab VM A.
#
# Usage: scripts/k7d-lab/acceptance-phase2.sh [case-id ...]
#
# Runs every case, or only the named ones, against the local Incus server.
# When K7D_EXPECT_SERVER is set, the server's environment.server_name must
# match it before anything is created. K7D_IMAGE names the k7d image (default
# ubuntu-24.04-k7d). Every instance, profile and project this script creates
# is named k7d-acc-* and is deleted on exit.
#
# Interactive checks drive `incus exec` and `incus console` through a pseudo
# terminal (a Python harness the script writes to its temporary directory).
#
# Fixtures (instances the cases share) are provisioned first and reported on
# FIXTURE lines; their boot time isn't part of any case. Each case prints one
# `PASS|FAIL <case-id> <detail>` line and fails when it runs past 120 seconds.
# The script exits 1 when any case fails.
set -u

K7D_IMAGE="${K7D_IMAGE:-ubuntu-24.04-k7d}"
POOL="${POOL:-lab}"
NETWORK="${NETWORK:-incusbr0}"
PROFILE="k7d-acc-prof"
MIXED="k7d-acc-mixed"
RP="k7d-acc-rp"
CASE_LIMIT=120
CONSOLE_PW="k7d-acc-pw"

ALL_CASES=(k7d-streams k7d-devices)
CASES=("$@")
[ "$#" -eq 0 ] && CASES=("${ALL_CASES[@]}")

TMP="$(mktemp -d)"
FAILS=0
DONE=0
TOTAL="${#CASES[@]}"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

now() { date +%s.%N; }
elapsed() { printf '%.2f' "$(echo "$(now) - $1" | bc)"; }

progress() {
	printf '##ITERATE-PROGRESS## {"done":%d,"total":%d,"message":"%s"}\n' "${DONE}" "${TOTAL}" "$1"
}

# detail appends a key=value pair to the current case's PASS/FAIL line.
detail() { printf '%s ' "$*" >>"${TMP}/detail"; }

# ck <description> <command...> runs a check and reports it when it fails.
ck() {
	local desc="$1"
	shift
	if ! "$@" >>"${TMP}/ck.log" 2>&1; then
		echo "check failed: ${desc}"
		tail -5 "${TMP}/ck.log" | sed 's/^/      /'
		return 1
	fi
}

# fails <description> <command...> expects a command to fail; its output lands in ${TMP}/err.
fails() {
	local desc="$1"
	shift
	if "$@" >"${TMP}/err" 2>&1; then
		echo "check failed: ${desc} (the command succeeded)"
		return 1
	fi
}

# err_has <text> checks the last expected failure's output.
err_has() {
	if ! grep -qi -- "$1" "${TMP}/err"; then
		echo "check failed: error output lacks \"$1\":"
		sed 's/^/      /' "${TMP}/err"
		return 1
	fi
}

no_instance() { ! incus info "$@" >/dev/null 2>&1; }
no_volume() {
	local name="$1"
	shift
	! incus storage volume list "${POOL}" -f csv -c n "$@" | grep -qx "${name}"
}

wait_agent() {
	local n="$1" limit="${2:-120}"
	shift 2
	for _ in $(seq 1 $((limit * 10))); do
		incus exec "${n}" "$@" -- true >/dev/null 2>&1 && return 0
		sleep 0.1
	done
	echo "instance ${n} did not accept exec within ${limit}s"
	return 1
}

launch_k7d() { incus launch -q "${K7D_IMAGE}" "$@" --vm -c vm.driver=k7d; }

# guest <instance> <command...> prints a command's output from the guest.
guest() {
	local n="$1"
	shift
	incus exec "${n}" -- "$@"
}

# shape <instance> prints "cpus=N mem_mib=M disk_gib=G nic=ADDR".
shape() {
	local n="$1" cpus mem disk nic
	cpus="$(guest "${n}" nproc)"
	mem="$(guest "${n}" awk '/^MemTotal:/ {print int($2 / 1024)}' /proc/meminfo)"
	disk="$(guest "${n}" lsblk -bdno SIZE /dev/vda | awk '{print $1 / 1073741824}')"
	nic="$(guest "${n}" sh -c 'ip -4 -o addr show dev eth0 2>/dev/null | awk "{print \$4}"; cat /sys/class/net/eth0/address 2>/dev/null' | paste -sd@)"
	echo "cpus=${cpus} mem_mib=${mem} disk_gib=${disk} nic=${nic:-none}"
}

# mem_near <MiB> <want MiB>: the guest reports between 85% and 100% of the configured RAM.
mem_near() { [ "$1" -le "$2" ] && [ "$1" -ge $(($2 * 85 / 100)) ]; }

# config_of <instance> [args]: expanded config and devices without volatile keys.
config_of() { incus config show "$@" --expanded | grep -v 'volatile\.'; }

# same_config <file> <instance> [args]: the instance's configuration matches a saved copy.
same_config() {
	local saved="$1"
	shift
	if ! config_of "$@" | diff -u "${saved}" - >"${TMP}/config.diff"; then
		echo "configuration changed:"
		sed 's/^/      /' "${TMP}/config.diff"
		return 1
	fi
}

# refused <description> <text> <saved-config> <instance> <command...>: the command fails
# with an error containing text, and the instance's configuration is unchanged.
refused() {
	local desc="$1" text="$2" saved="$3" inst="$4"
	shift 4
	fails "${desc}" "$@" || return 1
	err_has "${text}" || return 1
	same_config "${saved}" "${inst}" || return 1
}

write_harness() {
	cat >"${TMP}/k7d_term.py" <<'EOF'
"""Drives an interactive incus command through a pseudo terminal.

Usage: k7d_term.py exec|console <instance> [password]
Prints one line per check and exits 1 on the first failed check.
"""

import fcntl
import os
import pty
import re
import select
import signal
import struct
import sys
import termios
import time


class Term:
    def __init__(self, argv, rows, cols):
        self.buf = b""
        pid, fd = pty.fork()
        if pid == 0:
            fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
            os.execvp(argv[0], argv)
        self.pid, self.fd = pid, fd

    def send(self, text):
        os.write(self.fd, text.encode())

    def expect(self, pattern, timeout=20):
        deadline = time.time() + timeout
        rx = re.compile(pattern.encode())
        while True:
            m = rx.search(self.buf)
            if m:
                self.buf = self.buf[m.end():]
                return m
            left = deadline - time.time()
            if left <= 0:
                tail = self.buf[-400:].decode(errors="replace")
                raise AssertionError("timed out waiting for %r; last output: %r" % (pattern, tail))
            r, _, _ = select.select([self.fd], [], [], left)
            if r:
                try:
                    data = os.read(self.fd, 65536)
                except OSError:
                    data = b""
                if not data:
                    raise AssertionError("terminal closed waiting for %r; last output: %r" % (pattern, self.buf[-400:].decode(errors="replace")))
                self.buf += data

    def detach(self):
        # incus console reads Ctrl-A and q as separate keystrokes.
        self.send("\x01")
        time.sleep(0.3)
        self.send("q")

    def resize(self, rows, cols):
        fcntl.ioctl(self.fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
        os.kill(self.pid, signal.SIGWINCH)

    def wait(self, timeout=15):
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                r, _, _ = select.select([self.fd], [], [], 0.2)
                if r:
                    os.read(self.fd, 65536)
            except OSError:
                pass
            pid, status = os.waitpid(self.pid, os.WNOHANG)
            if pid:
                return os.waitstatus_to_exitcode(status)
        os.kill(self.pid, signal.SIGKILL)
        raise AssertionError("client did not exit within %ss" % timeout)


START = time.time()


def ok(msg):
    print("ok %s (%.1fs)" % (msg, time.time() - START), flush=True)


def run_exec(inst):
    t = Term(["incus", "exec", inst, "--", "bash", "--norc", "--noprofile"], 30, 100)
    t.send('export PS1="XP> "\r')
    t.expect("XP> ")
    t.send("tty\r")
    m = t.expect(r"(/dev/pts/\d+)\r\n")
    ok("tty=" + m.group(1).decode())
    t.send("stty size\r")
    t.expect(r"\r\n30 100\r\n")
    ok("size=30x100")
    t.resize(40, 120)
    time.sleep(1)
    t.send("stty size\r")
    t.expect(r"\r\n40 120\r\n")
    ok("resize=40x120")
    t.send("sleep 60\r")
    time.sleep(1)
    t.send("\x03")
    time.sleep(1)
    t.send("echo after-$((40+2))\r")
    t.expect(r"\r\nafter-42\r\n", timeout=10)
    ok("ctrl-c=interrupted")
    t.send("cat\r")
    time.sleep(1)
    t.send("stdin-line\r")
    t.expect(r"stdin-line\r\nstdin-line\r\n")
    t.send("\x04")
    time.sleep(1)
    t.send("echo eof-$((1+1))\r")
    t.expect(r"\r\neof-2\r\n", timeout=10)
    ok("eof=cat-ended")
    t.send("exit 7\r")
    rc = t.wait()
    if rc != 7:
        raise AssertionError("exit status %d, want 7" % rc)
    ok("rc=7")


def run_console(inst, password):
    t = Term(["incus", "console", inst], 30, 100)
    time.sleep(1)
    t.send("\r")
    t.expect(r"login: ", timeout=30)
    ok("login-prompt")
    t.send("root\r")
    t.expect("Password: ")
    t.send(password + "\r")
    time.sleep(1)
    t.send('export PS1="CP> "\r')
    t.expect("CP> ", timeout=20)
    ok("logged-in")
    t.send("stty size\r")
    t.expect(r"\r30 100\r\n")
    ok("size=30x100")
    t.resize(45, 132)
    time.sleep(1.5)
    t.send("stty size\r")
    t.expect(r"\r45 132\r\n")
    ok("resize=45x132")
    t.send("echo console-$((6*7))\r")
    t.expect(r"\rconsole-42\r\n")
    ok("round-trip")
    t.detach()
    rc = t.wait()
    if rc != 0:
        raise AssertionError("console client exit status %d" % rc)
    ok("detached")


def run_console_attach(inst):
    t = Term(["incus", "console", inst], 25, 80)
    time.sleep(1)
    t.send("\r")
    t.expect(r"login: ", timeout=30)
    t.detach()
    rc = t.wait()
    if rc != 0:
        raise AssertionError("console client exit status %d" % rc)
    ok("reattach")


try:
    if sys.argv[1] == "exec":
        run_exec(sys.argv[2])
    elif sys.argv[1] == "console":
        run_console(sys.argv[2], sys.argv[3])
    else:
        run_console_attach(sys.argv[2])
except AssertionError as e:
    print("fail " + str(e), flush=True)
    sys.exit(1)
EOF
}

CREATED=(k7d-acc-ks k7d-acc-kd k7d-acc-kx k7d-acc-kc)

cleanup() {
	for n in "${CREATED[@]}"; do
		incus delete -f "${n}" >/dev/null 2>&1 || true
	done
	for n in k7d-acc-r1 k7d-acc-r2; do
		incus delete -f --project "${RP}" "${n}" >/dev/null 2>&1 || true
	done
	incus profile delete --project "${RP}" default >/dev/null 2>&1 || true
	incus project delete "${RP}" >/dev/null 2>&1 || true
	incus profile delete "${PROFILE}" >/dev/null 2>&1 || true
	incus profile delete "${MIXED}" >/dev/null 2>&1 || true
	rm -rf "${TMP}"
}
trap cleanup EXIT

# run_case <case-id> runs case_<id> and prints its PASS/FAIL line.
run_case() {
	local id="$1" fn t0 rc secs
	fn="case_${id//-/_}"
	: >"${TMP}/detail"
	: >"${TMP}/ck.log"
	t0="$(now)"
	CASE_T0="${t0}"
	"${fn}" >"${TMP}/case.log" 2>&1
	rc=$?
	secs="$(elapsed "${t0}")"
	if [ "${rc}" -eq 0 ] && [ "$(echo "${secs} > ${CASE_LIMIT}" | bc)" -eq 1 ]; then
		echo "case ran ${secs}s, past the ${CASE_LIMIT}s limit" >>"${TMP}/case.log"
		rc=1
	fi
	DONE=$((DONE + 1))
	if [ "${rc}" -eq 0 ]; then
		printf 'PASS %s %s%ss\n' "${id}" "$(cat "${TMP}/detail")" "${secs}"
	else
		printf 'FAIL %s %s%ss\n' "${id}" "$(cat "${TMP}/detail")" "${secs}"
		sed 's/^/    | /' "${TMP}/case.log" | tail -30
		FAILS=$((FAILS + 1))
	fi
	progress "${id}"
}

# ---------------------------------------------------------------------------
# Cases
# ---------------------------------------------------------------------------

# Interactive exec and console work through a terminal, and file bytes and metadata survive
# push and pull.
case_k7d_streams() {
	local n=k7d-acc-ks out rc pid

	# Interactive exec: PTY, window size and resize, Ctrl-C, end of input, exit status.
	t1="$(now)"; python3 -I "${TMP}/k7d_term.py" exec "${n}" >"${TMP}/pty-exec.log" 2>&1
	rc=$?
	cat "${TMP}/pty-exec.log"
	[ "${rc}" -eq 0 ] || return 1
	detail "exec_pty=$(grep -c '^ok ' "${TMP}/pty-exec.log")/6"
	echo "exec done at $(elapsed "${CASE_T0}")s"

	# Non-interactive exec: a signal sent to the client reaches the command; end of input reaches it.
	incus exec -T "${n}" -- sh -c 'sleep 60 >/dev/null 2>&1 & p=$!; trap "kill $p; echo got-term; exit 3" TERM; wait $p' >"${TMP}/sig.out" 2>&1 &
	pid=$!
	sleep 2
	kill -TERM "${pid}"
	wait "${pid}"
	rc=$?
	grep -qx got-term "${TMP}/sig.out" && [ "${rc}" -eq 3 ] || { echo "signal forward: rc=${rc} out=$(cat "${TMP}/sig.out")"; return 1; }
	out="$(printf 'line1\nline2\n' | incus exec -T "${n}" -- wc -l)"
	[ "${out}" = 2 ] || { echo "stdin EOF: wc -l printed ${out}"; return 1; }
	detail "exec_signal=TERM->rc3 stdin_eof=ok"
	echo "step done at $(elapsed "${CASE_T0}")s"

	# Interactive console: login prompt, input and output, resize, detach, nothing left running.
	ck "set console password" sh -c "echo root:${CONSOLE_PW} | incus exec ${n} -- chpasswd" || return 1
	python3 -I "${TMP}/k7d_term.py" console "${n}" "${CONSOLE_PW}" >"${TMP}/pty-console.log" 2>&1
	rc=$?
	cat "${TMP}/pty-console.log"
	[ "${rc}" -eq 0 ] || return 1
	for _ in $(seq 1 50); do
		out="$(guest "${n}" sh -c 'ps -eo args | grep -E "^(/sbin/agetty --noclear --8bits|-bash)" || true')"
		[ -z "${out}" ] && break
		sleep 0.2
	done
	[ -z "${out}" ] || { echo "console session left running after detach: ${out}"; return 1; }
	python3 -I "${TMP}/k7d_term.py" reattach "${n}" >"${TMP}/pty-reattach.log" 2>&1 || { cat "${TMP}/pty-reattach.log"; return 1; }
	ck "serial log" bash -c "incus console ${n} --show-log | grep -q 'Linux version'" || return 1
	detail "console=login,io,resize,detach,reattach serial_log=ok"
	echo "step done at $(elapsed "${CASE_T0}")s"

	# Files: a 64 MiB random binary both ways, with mode, owner and group.
	dd if=/dev/urandom of="${TMP}/big.bin" bs=1M count=64 status=none
	chmod 0751 "${TMP}/big.bin"
	local sum
	sum="$(sha256sum "${TMP}/big.bin" | cut -d' ' -f1)"
	ck "push" incus file push --mode 0640 --uid 1000 --gid 1001 "${TMP}/big.bin" "${n}/root/big.bin" || return 1
	out="$(guest "${n}" sh -c 'sha256sum /root/big.bin | cut -d" " -f1; stat -c "%a %u %g %s" /root/big.bin')"
	[ "${out}" = "$(printf '%s\n640 1000 1001 67108864' "${sum}")" ] || { echo "guest copy: ${out}"; return 1; }
	ck "pull" incus file pull "${n}/root/big.bin" "${TMP}/back.bin" || return 1
	[ "$(sha256sum "${TMP}/back.bin" | cut -d' ' -f1)" = "${sum}" ] || { echo "pulled digest differs"; return 1; }
	[ "$(stat -c %a "${TMP}/back.bin")" = 640 ] || { echo "pulled mode $(stat -c %a "${TMP}/back.bin")"; return 1; }
	ck "push keeping local mode" incus file push "${TMP}/big.bin" "${n}/root/big2.bin" || return 1
	out="$(guest "${n}" stat -c '%a %u %g' /root/big2.bin)"
	[ "${out}" = "751 0 0" ] || { echo "push without flags: ${out}"; return 1; }
	detail "file=64MiB sha256=${sum:0:12} push_meta=640:1000:1001 pull_mode=640 local_mode=751"
	echo "step done at $(elapsed "${CASE_T0}")s"

	# Recursive push and pull with nested directories, modes and a symlink; parents created with -p.
	mkdir -p "${TMP}/tree/a/b"
	echo one >"${TMP}/tree/a/one"
	head -c 300000 /dev/urandom >"${TMP}/tree/a/b/two"
	chmod 0600 "${TMP}/tree/a/one"
	chmod 0700 "${TMP}/tree/a/b"
	ln -s one "${TMP}/tree/a/link"
	ck "recursive push" incus file push -r "${TMP}/tree" "${n}/root/" || return 1
	# incus-agent's SFTP server (shared by every VM driver) stores a relative symlink target
	# resolved against /, so only the link type is checked.
	out="$(guest "${n}" sh -c 'cd /root/tree && stat -c "%n %a %F" a/one a/b a/link && sha256sum a/b/two | cut -d" " -f1')"
	[ "${out}" = "$(printf 'a/one 600 regular file\na/b 700 directory\na/link 777 symbolic link\n%s' "$(sha256sum "${TMP}/tree/a/b/two" | cut -d' ' -f1)")" ] || { echo "recursive push: ${out}"; return 1; }
	detail "symlink_target=$(guest "${n}" readlink /root/tree/a/link)"
	mkdir -p "${TMP}/pulled"
	ck "recursive pull" incus file pull -r "${n}/root/tree" "${TMP}/pulled/" || return 1
	(cd "${TMP}/tree" && find . -type f -exec sha256sum {} + | sort) >"${TMP}/tree.sums"
	(cd "${TMP}/pulled/tree" && find . -type f -exec sha256sum {} + | sort) >"${TMP}/pulled.sums"
	cmp -s "${TMP}/tree.sums" "${TMP}/pulled.sums" || { echo "recursive pull differs"; diff "${TMP}/tree.sums" "${TMP}/pulled.sums"; return 1; }
	[ "$(stat -c %a "${TMP}/pulled/tree/a/one")" = 600 ] || { echo "pulled tree mode $(stat -c %a "${TMP}/pulled/tree/a/one")"; return 1; }
	[ -L "${TMP}/pulled/tree/a/link" ] || { echo "pulled tree lacks the symlink"; return 1; }
	ck "push -p" incus file push -p "${TMP}/tree/a/one" "${n}/root/x/y/z/one" || return 1
	ck "delete" incus file delete "${n}/root/x/y/z/one" || return 1
	fails "deleted file" incus exec "${n}" -- test -e /root/x/y/z/one || return 1
	detail "recursive=modes,symlink,digests push_p=ok delete=ok"
}

# Boot settings from profiles and overrides reach the guest; unsupported or live changes are
# refused with nothing changed; a resource-limited, restricted project holds its limits.
case_k7d_devices() {
	local n=k7d-acc-kd s

	# Profile: 2 vCPUs, 1536 MiB, a 20 GiB root disk (the image needs 16 GiB) and a NIC, plus a
	# container-only device.
	incus profile create "${PROFILE}" >/dev/null 2>&1 || true
	ck "profile" incus profile set "${PROFILE}" limits.cpu=2 limits.memory=1536MiB || return 1
	ck "profile root" incus profile device add "${PROFILE}" root disk path=/ pool="${POOL}" size=20GiB || return 1
	ck "profile nic" incus profile device add "${PROFILE}" eth0 nic network="${NETWORK}" name=eth0 || return 1
	incus profile create "${MIXED}" >/dev/null 2>&1 || true
	ck "mixed profile" incus profile device add "${MIXED}" kmsg unix-char path=/dev/kmsg || return 1
	ck "launch" launch_k7d "${n}" -p default -p "${PROFILE}" -p "${MIXED}" || return 1
	ck "agent" wait_agent "${n}" 90 || return 1
	s="$(shape "${n}")"
	echo "profile shape: ${s}"
	set -- ${s//=/ }
	[ "$2" = 2 ] && mem_near "$4" 1536 && [ "$6" = 20 ] && [ "$8" = 10.200.0.2/24@aa:bb:00:00:00:02 ] || { echo "profile shape wrong: ${s}"; return 1; }
	incus list "^${n}\$" -f csv -c 4 | grep -q '10.200.0.2 (eth0)' || { echo "incus list lacks the address"; return 1; }
	detail "profile:${s// /,}"

	# Running: unsupported live changes are refused and nothing changes.
	config_of "${n}" >"${TMP}/saved"
	refused "live cpu" "isn't supported by the k7d VM driver" "${TMP}/saved" "${n}" incus config set "${n}" limits.cpu=4 || return 1
	refused "live memory" "isn't supported by the k7d VM driver" "${TMP}/saved" "${n}" incus config set "${n}" limits.memory=3GiB || return 1
	refused "live root size" "isn't supported by the k7d VM driver" "${TMP}/saved" "${n}" incus config device override "${n}" root size=28GiB || return 1
	refused "live nic add" "isn't supported by the k7d VM driver" "${TMP}/saved" "${n}" incus config device add "${n}" eth1 nic network="${NETWORK}" || return 1
	cp "${TMP}/saved" "${TMP}/saved-p"
	incus profile show "${PROFILE}" >"${TMP}/prof-before"
	fails "live profile memory" incus profile set "${PROFILE}" limits.memory=3GiB || return 1
	err_has "refuses the profile change" || return 1
	incus profile show "${PROFILE}" | diff -q "${TMP}/prof-before" - >/dev/null || { echo "profile changed after refusal"; return 1; }
	same_config "${TMP}/saved" "${n}" || return 1
	ck "live user key" incus config set "${n}" user.k7d-acc=1 || return 1
	[ "$(guest "${n}" nproc)" = 2 ] || { echo "guest changed"; return 1; }
	detail "live_refused=cpu,memory,root_size,nic_add,profile_memory live_user_key=ok"

	# Stopped: per-instance overrides apply at the next boot.
	ck "stop" incus stop "${n}" || return 1
	ck "override cpu/mem" incus config set "${n}" limits.cpu=3 limits.memory=2GiB limits.cpu.allowance=50ms/100ms || return 1
	ck "override root size" incus config device override "${n}" root size=24GiB || return 1
	ck "start" incus start "${n}" || return 1
	ck "agent" wait_agent "${n}" 60 || return 1
	s="$(shape "${n}")"
	echo "override shape: ${s}"
	set -- ${s//=/ }
	[ "$2" = 3 ] && mem_near "$4" 2048 && [ "$6" = 24 ] && [ "$8" = 10.200.0.2/24@aa:bb:00:00:00:02 ] || { echo "override shape wrong: ${s}"; return 1; }
	# k7d applies the CPU quota to the VM's vCPU threads in its own cgroup.
	grep -qx "50000 100000" /sys/fs/cgroup/system.slice/k7d.service/vm/*/cpu.max || { echo "no k7d VM cgroup with cpu.max 50000 100000"; return 1; }
	detail "override:${s// /,},cpu.max=50000/100000"

	# Stopped: what k7d can't provide is refused and nothing changes.
	ck "stop" incus stop "${n}" || return 1
	config_of "${n}" >"${TMP}/saved"
	refused "second NIC" "A second NIC" "${TMP}/saved" "${n}" incus config device add "${n}" eth1 nic network="${NETWORK}" || return 1
	refused "data disk" "k7d attaches only the root disk" "${TMP}/saved" "${n}" incus config device add "${n}" data disk source=/srv path=/srv || return 1
	refused "tpm" "of type \"tpm\"" "${TMP}/saved" "${n}" incus config device add "${n}" vtpm tpm || return 1
	refused "nic hwaddr" "Property \"hwaddr\"" "${TMP}/saved" "${n}" incus config device override "${n}" eth0 hwaddr=00:16:3e:00:00:42 || return 1
	refused "cpu set" "A CPU set or range" "${TMP}/saved" "${n}" incus config set "${n}" limits.cpu=0-1 || return 1
	refused "memory percent" "A percentage in limits.memory" "${TMP}/saved" "${n}" incus config set "${n}" limits.memory=50% || return 1
	refused "root shrink" "cannot be shrunk" "${TMP}/saved" "${n}" incus config device set "${n}" root size=20GiB || return 1
	incus profile show "${MIXED}" >"${TMP}/mixed-before"
	fails "profile gpu" incus profile device add "${MIXED}" gpu0 gpu || return 1
	err_has "refuses the profile change" || return 1
	incus profile show "${MIXED}" | diff -q "${TMP}/mixed-before" - >/dev/null || { echo "mixed profile changed after refusal"; return 1; }
	same_config "${TMP}/saved" "${n}" || return 1
	ck "start after refusals" incus start "${n}" || return 1
	ck "agent" wait_agent "${n}" 60 || return 1
	[ "$(guest "${n}" nproc)" = 3 ] || { echo "guest changed after refusals"; return 1; }
	detail "stopped_refused=nic2,data_disk,tpm,hwaddr,cpuset,mem_pct,root_shrink,profile_gpu"

	# Masking the profile's NIC with a none device boots the VM without a NIC.
	ck "second VM" launch_k7d k7d-acc-kx -p default -c limits.memory=1GiB || return 1
	ck "stop" incus stop k7d-acc-kx || return 1
	ck "mask nic" incus config device add k7d-acc-kx eth0 none || return 1
	ck "start" incus start k7d-acc-kx || return 1
	ck "agent" wait_agent k7d-acc-kx 60 || return 1
	[ "$(guest k7d-acc-kx sh -c 'ls /sys/class/net | grep -cv "^lo$"')" = 0 ] || { echo "no-NIC VM has a NIC"; return 1; }
	incus delete -f k7d-acc-kx >/dev/null 2>&1
	detail "no_nic=ok"

	# A restricted project with resource limits: within limits works, beyond them is refused.
	ck "project" incus project create "${RP}" -c features.images=false -c features.profiles=true -c restricted=true -c limits.cpu=3 -c limits.memory=3GiB || return 1
	ck "project profile root" incus profile device add --project "${RP}" default root disk path=/ pool="${POOL}" || return 1
	ck "launch in project" incus launch -q "${K7D_IMAGE}" k7d-acc-r1 --project "${RP}" --vm -c vm.driver=k7d -c limits.cpu=2 -c limits.memory=1GiB || return 1
	ck "agent" wait_agent k7d-acc-r1 60 --project "${RP}" || return 1
	[ "$(incus exec --project "${RP}" k7d-acc-r1 -- nproc)" = 2 ] || { echo "project VM nproc"; return 1; }
	ck "stop" incus stop --project "${RP}" k7d-acc-r1 || return 1
	config_of --project "${RP}" k7d-acc-r1 >"${TMP}/saved"
	fails "over project cpu" incus config set --project "${RP}" k7d-acc-r1 limits.cpu=4 || return 1
	err_has "limit" || return 1
	same_config "${TMP}/saved" --project "${RP}" k7d-acc-r1 || return 1
	fails "second VM over the limit" incus init -q "${K7D_IMAGE}" k7d-acc-r2 --project "${RP}" --vm -c vm.driver=k7d -c limits.cpu=2 -c limits.memory=1GiB || return 1
	err_has "limit" || return 1
	ck "no second instance" no_instance --project "${RP}" k7d-acc-r2 || return 1
	ck "no second volume" no_volume k7d-acc-r2 --project "${RP}" || return 1
	detail "project=restricted,limits.cpu=3:in-limit_ok,over_limit_refused"
}

# ---------------------------------------------------------------------------
# Preflight and fixtures
# ---------------------------------------------------------------------------

server="$(incus query /1.0 | jq -r .environment.server_name)"
if [ -n "${K7D_EXPECT_SERVER:-}" ] && [ "${server}" != "${K7D_EXPECT_SERVER}" ]; then
	echo "FAIL preflight server is ${server}, expected ${K7D_EXPECT_SERVER}"
	exit 1
fi

client_bin="$(readlink -f "$(command -v incus)")"
server_bin="$(readlink -f "/proc/$(pidof incusd)/exe")"
revision="$(cat /opt/incus-k7d/REVISION 2>/dev/null)"
case "${client_bin}:${server_bin}" in
/opt/incus-k7d/bin/incus:/opt/incus-k7d/bin/incusd) ;;
*)
	echo "FAIL preflight client=${client_bin} server=${server_bin} aren't the branch build"
	exit 1
	;;
esac
echo "INFO server=${server} client=${client_bin} server_bin=${server_bin} revision=\"${revision}\""

write_harness

need() { for c in "${CASES[@]}"; do [[ " $* " == *" ${c} "* ]] && return 0; done; return 1; }

fixture() {
	local name="$1" t0
	shift
	t0="$(now)"
	if "$@" >"${TMP}/fixture-${name}.log" 2>&1; then
		echo "FIXTURE ${name} ready $(elapsed "${t0}")s"
	else
		echo "FIXTURE ${name} failed"
		sed 's/^/    | /' "${TMP}/fixture-${name}.log" | tail -10
	fi
}

fixture_k7d() { launch_k7d "$1" -c limits.memory=1GiB && wait_agent "$1" 90; }

need k7d-streams && fixture k7d-acc-ks fixture_k7d k7d-acc-ks

for c in "${CASES[@]}"; do
	run_case "${c}"
done

if [ "${FAILS}" -gt 0 ]; then
	echo "acceptance-phase2: ${FAILS} of ${TOTAL} cases failed"
	exit 1
fi
echo "acceptance-phase2: ${TOTAL} of ${TOTAL} cases passed"
