#!/bin/bash
# Phase 1 acceptance suite for the k7d VM driver, run as root inside lab VM A.
#
# Usage: scripts/k7d-lab/acceptance-phase1.sh [case-id ...]
#
# Runs every case, or only the named ones, against the local Incus server.
# When K7D_EXPECT_SERVER is set, the server's environment.server_name must
# match it before anything is created. K7D_IMAGE names the k7d image (default
# ubuntu-24.04-k7d) and QEMU_IMAGE the QEMU image (default images:ubuntu/24.04).
# Every instance this script creates is named k7d-acc-* and is deleted on exit.
#
# Fixtures (instances the cases share) are provisioned first and reported on
# FIXTURE lines; their boot time isn't part of any case. Each case prints one
# `PASS|FAIL <case-id> <detail>` line and fails when it runs past 120 seconds.
# The script exits 1 when any case fails.
set -u

K7D_IMAGE="${K7D_IMAGE:-ubuntu-24.04-k7d}"
QEMU_IMAGE="${QEMU_IMAGE:-images:ubuntu/24.04}"
POOL="${POOL:-lab}"
INCUS_DIR="${INCUS_DIR:-/var/lib/incus}"
FAULT_DIR="${INCUS_DIR}/k7d/fault"
FORK_RECORDS="${INCUS_DIR}/k7d/forks"
P2="k7d-acc-p2"
CASE_LIMIT=120

ALL_CASES=(vmm-registry-both k7d-dispatch vmm-registry-unknown vmm-registry-immutable k7d-lifecycle k7d-authorization k7d-live-fork k7d-fork-cancel k7d-fork-retry vmm-registry-default-missing k7d-no-backend)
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
status_of() { incus list "$@" -f csv -c s 2>/dev/null; }
want_status() {
	local n="$1" want="$2" s
	for _ in $(seq 1 60); do
		s="$(status_of "^${n}\$")"
		[ "${s}" = "${want}" ] && return 0
		sleep 0.5
	done
	echo "instance ${n} is ${s}, not ${want}"
	return 1
}

wait_agent() {
	local n="$1" limit="${2:-120}"
	for _ in $(seq 1 $((limit * 10))); do
		incus exec "${n}" -- true >/dev/null 2>&1 && return 0
		sleep 0.1
	done
	echo "instance ${n} did not accept exec within ${limit}s"
	return 1
}

# qemu_pid_for <instance> prints the QEMU process running an instance.
qemu_pid_for() {
	local p
	for p in $(pgrep qemu-system); do
		tr '\0' ' ' <"/proc/${p}/cmdline" | grep -q -- "-name $1 " && echo "${p}"
	done
	return 0
}

k7d_vms() { k7c '{"op":"list_vms"}' | jq -r '.vms[] | "\(.vm_id) \(.sandbox_id)"'; }
k7d_vm_count() { k7d_vms | grep -c . || true; }
sandbox_of() { incus config get "$@" volatile.k7d.sandbox_id; }
k7d_has_sandbox() { k7d_vms | awk '{print $2}' | grep -qx "$1"; }
drivers() { incus query /1.0 | jq -r '.environment.driver'; }
pending_forks() { find "${FORK_RECORDS}" -name '*.json' 2>/dev/null | wc -l; }

restart_incus() {
	systemctl restart incus-k7d.service || return 1
	incus admin waitready --timeout=60
}

# wait_incus waits until a restarted incusd finished its startup, including fork reconciliation.
wait_incus() {
	for _ in $(seq 1 120); do
		incus admin waitready --timeout=60 >/dev/null 2>&1 && return 0
		sleep 0.5
	done
	echo "incusd did not come back within 60s"
	return 1
}

launch_k7d() { incus launch "${K7D_IMAGE}" "$@" --vm -c vm.driver=k7d -c limits.memory=1GiB; }

CREATED=(k7d-acc-kv k7d-acc-qv k7d-acc-kl k7d-acc-kl2 k7d-acc-kf k7d-acc-kf-c k7d-acc-kr k7d-acc-kr-c k7d-acc-qv-c k7d-acc-x)

# remove_trust <name>: drop the restricted client's certificate and any unused token by name.
remove_trust() {
	local fp
	for fp in $(incus config trust list -f csv -c nf | awk -F, -v n="$1" '$1 == n {print $2}'); do
		incus config trust remove "${fp}" >/dev/null 2>&1 || true
	done
	incus config trust revoke-token "$1" >/dev/null 2>&1 || true
}

cleanup() {
	rm -f "${FAULT_DIR}/fork-after-daemon" "${FAULT_DIR}/fork-hold-after-daemon"
	if mountpoint -q /usr/bin/qemu-system-x86_64 2>/dev/null; then
		umount /usr/bin/qemu-system-x86_64
		restart_incus >/dev/null 2>&1
	fi
	if ! systemctl -q is-active k7d.service; then
		systemctl start k7d.service
		restart_incus >/dev/null 2>&1
	fi
	for n in "${CREATED[@]}"; do
		incus delete -f "${n}" >/dev/null 2>&1 || true
	done
	incus delete -f --project "${P2}" k7d-acc-kp >/dev/null 2>&1 || true
	incus project delete "${P2}" >/dev/null 2>&1 || true
	remove_trust k7d-acc-rc
	incus config unset core.https_address >/dev/null 2>&1 || true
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
		sed 's/^/    | /' "${TMP}/case.log" | tail -25
		FAILS=$((FAILS + 1))
	fi
	progress "${id}"
}

# ---------------------------------------------------------------------------
# Cases
# ---------------------------------------------------------------------------

# A QEMU VM and a k7d VM run side by side and both agents answer; GET /1.0 lists every driver.
case_vmm_registry_both() {
	local d
	d="$(drivers)"
	detail "drivers=\"${d}\""
	for want in k7d lxc qemu; do
		echo "${d}" | tr -d ' ' | tr '|' '\n' | grep -qx "${want}" || { echo "driver ${want} missing from ${d}"; return 1; }
	done
	ck "k7d VM running" want_status k7d-acc-kv RUNNING || return 1
	ck "QEMU VM running" want_status k7d-acc-qv RUNNING || return 1
	incus exec k7d-acc-kv -- sh -c 'echo agent-k7d' >"${TMP}/kv.out" 2>&1 &
	incus exec k7d-acc-qv -- sh -c 'echo agent-qemu' >"${TMP}/qv.out" 2>&1 &
	wait
	grep -qx agent-k7d "${TMP}/kv.out" || { echo "k7d agent: $(cat "${TMP}/kv.out")"; return 1; }
	grep -qx agent-qemu "${TMP}/qv.out" || { echo "QEMU agent: $(cat "${TMP}/qv.out")"; return 1; }
	detail "agents=k7d,qemu"
}

# vm.driver=k7d dispatches to k7d; an absent key dispatches to QEMU.
case_k7d_dispatch() {
	local sb
	[ "$(incus config get k7d-acc-kv vm.driver)" = k7d ] || { echo "kv vm.driver isn't k7d"; return 1; }
	[ -z "$(incus config get k7d-acc-qv vm.driver)" ] || { echo "qv has vm.driver set"; return 1; }
	sb="$(sandbox_of k7d-acc-kv)"
	ck "k7d runs kv (${sb})" k7d_has_sandbox "${sb}" || return 1
	[ -z "$(qemu_pid_for k7d-acc-kv)" ] || { echo "a QEMU process runs kv"; return 1; }
	[ -n "$(qemu_pid_for k7d-acc-qv)" ] || { echo "no QEMU process runs qv"; return 1; }
	[ -z "$(incus config get k7d-acc-qv volatile.k7d.sandbox_id)" ] || { echo "qv has a k7d identity"; return 1; }
	detail "kv=k7d:${sb%%_*} qv=qemu:pid$(qemu_pid_for k7d-acc-qv)"
}

# An unregistered driver and an incompatible pairing are refused with nothing left behind.
case_vmm_registry_unknown() {
	fails "unknown driver" incus init "${K7D_IMAGE}" k7d-acc-x --vm -c vm.driver=bogus || return 1
	err_has 'Unknown instance driver "bogus"' || return 1
	ck "no instance" no_instance k7d-acc-x || return 1
	ck "no volume" no_volume k7d-acc-x || return 1
	fails "k7d driver on a container" incus init "${QEMU_IMAGE}" k7d-acc-x -c vm.driver=k7d || return 1
	err_has "vm.driver" || return 1
	ck "no instance" no_instance k7d-acc-x || return 1
	ck "no volume" no_volume k7d-acc-x || return 1
	detail "unknown=rejected container=rejected"
}

# vm.driver can't change after create and can't live in a profile.
case_vmm_registry_immutable() {
	fails "config set" incus config set k7d-acc-kv vm.driver qemu || return 1
	err_has "can't be changed" || return 1
	fails "PATCH" incus query -X PATCH /1.0/instances/k7d-acc-kv -d '{"config":{"vm.driver":"qemu"}}' || return 1
	err_has "can't be changed" || return 1
	fails "unset" incus config unset k7d-acc-kv vm.driver || return 1
	err_has "can't be changed" || return 1
	fails "profile" incus profile set default vm.driver k7d || return 1
	err_has "can only be set on instances" || return 1
	[ "$(incus config get k7d-acc-kv vm.driver)" = k7d ] || { echo "vm.driver changed"; return 1; }
	[ -z "$(incus profile get default vm.driver)" ] || { echo "profile holds vm.driver"; return 1; }
	detail "set=rejected patch=rejected unset=rejected profile=rejected"
}

# Ubuntu 24.04 on k7d through the whole instance lifecycle.
case_k7d_lifecycle() {
	local t0 uuid sb out rc
	# A QEMU-format image fails before any volume exists.
	fails "cross-format image" incus init "${QEMU_IMAGE}" k7d-acc-x --vm -c vm.driver=k7d || return 1
	err_has 'built for VM driver "qemu"' || return 1
	ck "no instance" no_instance k7d-acc-x || return 1
	ck "no volume" no_volume k7d-acc-x || return 1

	ck "init" incus init "${K7D_IMAGE}" k7d-acc-kl --vm -c vm.driver=k7d || return 1
	ck "volume exists" bash -c "incus storage volume list ${POOL} -f csv -c n | grep -qx k7d-acc-kl" || return 1
	t0="$(now)"
	ck "start" incus start k7d-acc-kl || return 1
	ck "agent" wait_agent k7d-acc-kl 60 || return 1
	detail "boot_to_exec=$(elapsed "${t0}")s"
	ck "list RUNNING with IPv4" bash -c 'incus list ^k7d-acc-kl$ -f csv -c s4 | grep -q "^RUNNING,10\.200\."' || return 1
	ck "info" bash -c 'incus info k7d-acc-kl | grep -q "Status: RUNNING"' || return 1
	ck "config show" bash -c 'incus config show k7d-acc-kl | grep -q "vm.driver: k7d"' || return 1
	out="$(incus exec k7d-acc-kl -- sh -c '. /etc/os-release; echo $VERSION_ID')"
	[ "${out}" = "24.04" ] || { echo "VERSION_ID=${out}"; return 1; }
	detail "VERSION_ID=${out}"

	# Exit status and separate streams.
	incus exec k7d-acc-kl -- sh -c 'echo to-out; echo to-err >&2; exit 7' >"${TMP}/o" 2>"${TMP}/e"
	rc=$?
	[ "${rc}" -eq 7 ] && grep -qx to-out "${TMP}/o" && grep -qx to-err "${TMP}/e" && ! grep -q to-err "${TMP}/o" || { echo "exec rc=${rc} out=$(cat "${TMP}/o") err=$(cat "${TMP}/e")"; return 1; }
	out="$(echo stdin-data | incus exec k7d-acc-kl -- cat)"
	[ "${out}" = stdin-data ] || { echo "stdin round trip: ${out}"; return 1; }
	detail "exec=rc7,stdout,stderr,stdin"

	ck "serial log" bash -c 'incus console k7d-acc-kl --show-log | grep -q "Linux version"' || return 1
	fails "VGA console" timeout 10 incus console k7d-acc-kl --type vga || return 1
	err_has "isn't supported by the k7d VM driver" || return 1
	fails "memory dump" timeout 10 incus debug dump-memory k7d-acc-kl "${TMP}/mem.elf" || return 1
	err_has "isn't supported by the k7d VM driver" || return 1
	detail "vga=unsupported dump=unsupported"

	ck "pause" incus pause k7d-acc-kl || return 1
	ck "FROZEN" want_status k7d-acc-kl FROZEN || return 1
	ck "resume" incus resume k7d-acc-kl || return 1
	ck "RUNNING" want_status k7d-acc-kl RUNNING || return 1
	ck "exec after resume" incus exec k7d-acc-kl -- true || return 1

	ck "marker" incus exec k7d-acc-kl -- sh -c 'echo persisted > /root/k7d-acc-marker; sync' || return 1
	ck "stop" incus stop k7d-acc-kl || return 1
	ck "STOPPED" want_status k7d-acc-kl STOPPED || return 1
	ck "serial log after stop" bash -c 'incus console k7d-acc-kl --show-log | grep -q "Linux version"' || return 1

	uuid="$(incus config get k7d-acc-kl volatile.uuid)"
	sb="$(sandbox_of k7d-acc-kl)"
	ck "rename" incus rename k7d-acc-kl k7d-acc-kl2 || return 1
	[ "$(incus config get k7d-acc-kl2 volatile.uuid)" = "${uuid}" ] && [ "$(sandbox_of k7d-acc-kl2)" = "${sb}" ] || { echo "identity changed on rename"; return 1; }
	detail "identity=stable"

	ck "start renamed" incus start k7d-acc-kl2 || return 1
	ck "agent after start" wait_agent k7d-acc-kl2 60 || return 1
	out="$(incus exec k7d-acc-kl2 -- cat /root/k7d-acc-marker)"
	[ "${out}" = persisted ] || { echo "marker after stop/start: ${out}"; return 1; }
	ck "restart" incus restart k7d-acc-kl2 || return 1
	ck "agent after restart" wait_agent k7d-acc-kl2 60 || return 1
	out="$(incus exec k7d-acc-kl2 -- cat /root/k7d-acc-marker)"
	[ "${out}" = persisted ] || { echo "marker after restart: ${out}"; return 1; }
	ck "k7d runs it" k7d_has_sandbox "${sb}" || return 1
	detail "persist=stop/start,restart"

	ck "delete" incus delete -f k7d-acc-kl2 || return 1
	ck "no instance" no_instance k7d-acc-kl2 || return 1
	ck "no volume" no_volume k7d-acc-kl2 || return 1
	ck "k7d VM gone" bash -c "! k7c '{\"op\":\"list_vms\"}' | grep -q ${sb}" || return 1
	detail "delete=vm,volume"
}

# A client restricted to another project can't reach, fork or delete a k7d VM, and deleting
# its own instance removes only what that instance owns.
case_k7d_authorization() {
	local token rc_conf sb_kv sb_kp
	rc_conf="${TMP}/rc"
	mkdir -p "${rc_conf}"
	ck "https listener" incus config set core.https_address 127.0.0.1:8443 || return 1
	ck "project" incus project create "${P2}" -c features.images=false -c features.profiles=false || return 1
	token="$(incus config trust add k7d-acc-rc --restricted --projects "${P2}" -q)"
	[ -n "${token}" ] || { echo "no trust token"; return 1; }
	ck "restricted remote" env INCUS_CONF="${rc_conf}" incus remote add acc "${token}" --accept-certificate -q || return 1
	rinc() { env INCUS_CONF="${rc_conf}" incus "$@"; }

	ck "restricted launch in ${P2}" rinc launch "${K7D_IMAGE}" acc:k7d-acc-kp --project "${P2}" --vm -c vm.driver=k7d || return 1
	ck "restricted exec own" bash -c "for i in \$(seq 1 600); do env INCUS_CONF=${rc_conf} incus exec acc:k7d-acc-kp --project ${P2} -- true 2>/dev/null && exit 0; sleep 0.1; done; exit 1" || return 1

	fails "exec in default" rinc exec acc:k7d-acc-kv --project default -- true || return 1
	fails "fork in default" rinc fork acc:k7d-acc-kv k7d-acc-x --project default || return 1
	ck "no fork child" no_instance k7d-acc-x || return 1
	fails "delete in default" rinc delete -f acc:k7d-acc-kv --project default || return 1
	ck "kv still running" want_status k7d-acc-kv RUNNING || return 1
	ck "kv hidden from ${P2}" bash -c "! env INCUS_CONF=${rc_conf} incus list acc: --project ${P2} -f csv -c n | grep -q k7d-acc-kv" || return 1
	detail "foreign_exec=denied foreign_fork=denied foreign_delete=denied"

	sb_kv="$(sandbox_of k7d-acc-kv)"
	sb_kp="$(incus config get --project "${P2}" k7d-acc-kp volatile.k7d.sandbox_id)"
	[[ "${sb_kp}" == *"_${P2}" ]] && [[ "${sb_kv}" == *_default ]] || { echo "identities not project-scoped: ${sb_kp} ${sb_kv}"; return 1; }
	ck "restricted delete own" rinc delete -f acc:k7d-acc-kp --project "${P2}" || return 1
	ck "kp volume gone" no_volume k7d-acc-kp --project "${P2}" || return 1
	ck "kp VM gone" bash -c "! k7c '{\"op\":\"list_vms\"}' | grep -q ${sb_kp}" || return 1
	ck "kv untouched" k7d_has_sandbox "${sb_kv}" || return 1
	ck "kv exec" incus exec k7d-acc-kv -- true || return 1
	detail "own_delete=vm,volume other=intact"

	incus remote remove acc >/dev/null 2>&1
	remove_trust k7d-acc-rc
	incus project delete "${P2}" >/dev/null 2>&1
	incus config unset core.https_address >/dev/null 2>&1
	return 0
}

# Same-member live fork through the CLI and API.
case_k7d_live_fork() {
	local t0 t1 fork_s exec_s ram sb_c before
	ram="ram-$$-${RANDOM}"
	ck "RAM value" incus exec k7d-acc-kf -- sh -c "echo ${ram} > /dev/shm/k7d-acc-ram" || return 1
	ck "source marker" incus exec k7d-acc-kf -- sh -c 'echo before-fork > /root/k7d-acc-src; sync' || return 1
	before="$(k7d_vm_count)"

	t0="$(now)"
	ck "fork" incus fork k7d-acc-kf k7d-acc-kf-c || return 1
	fork_s="$(elapsed "${t0}")"
	t1="$(now)"
	ck "child agent" wait_agent k7d-acc-kf-c 30 || return 1
	exec_s="$(elapsed "${t1}")"
	detail "fork_response=${fork_s}s first_child_exec=${exec_s}s"

	[ "$(incus exec k7d-acc-kf -- cat /dev/shm/k7d-acc-ram)" = "${ram}" ] || { echo "source lost RAM value"; return 1; }
	[ "$(incus exec k7d-acc-kf-c -- cat /dev/shm/k7d-acc-ram)" = "${ram}" ] || { echo "child lacks RAM value"; return 1; }
	[ "$(incus exec k7d-acc-kf-c -- cat /root/k7d-acc-src)" = before-fork ] || { echo "child lacks pre-fork disk state"; return 1; }
	detail "ram=both"

	# Independent disks: each side's new marker stays on its side.
	ck "child marker" incus exec k7d-acc-kf-c -- sh -c 'echo child > /root/k7d-acc-child; sync' || return 1
	ck "source marker after fork" incus exec k7d-acc-kf -- sh -c 'echo source > /root/k7d-acc-source; sync' || return 1
	ck "source lacks child marker" bash -c '! incus exec k7d-acc-kf -- test -e /root/k7d-acc-child' || return 1
	ck "child lacks source marker" bash -c '! incus exec k7d-acc-kf-c -- test -e /root/k7d-acc-source' || return 1
	detail "disks=independent"

	# Both guests answer at the same time, each with its own disk.
	incus exec k7d-acc-kf -- cat /root/k7d-acc-source >"${TMP}/a" 2>&1 &
	incus exec k7d-acc-kf-c -- cat /root/k7d-acc-child >"${TMP}/b" 2>&1 &
	wait
	grep -qx source "${TMP}/a" && grep -qx child "${TMP}/b" || { echo "concurrent exec: $(cat "${TMP}/a") / $(cat "${TMP}/b")"; return 1; }
	detail "concurrent=ok"

	# Per-child network: the child gets its own k7d bridge.
	sb_c="$(sandbox_of k7d-acc-kf-c)"
	ck "child bridge" bash -c "ip -br link | grep -q '^k7-br-${sb_c:0:3}'" || return 1
	[ "$(sandbox_of k7d-acc-kf | cut -c1-10)" != "${sb_c:0:10}" ] || { echo "child shares the source's bridge key"; return 1; }
	ck "child IPv4" bash -c 'incus list ^k7d-acc-kf-c$ -f csv -c 4 | grep -q 10.200.0' || return 1
	[ "$(k7d_vm_count)" -eq $((before + 1)) ] || { echo "k7d VMs: before=${before} after=$(k7d_vm_count)"; return 1; }

	ck "child volume listed" bash -c "incus storage volume list ${POOL} -f csv -c n | grep -qx k7d-acc-kf-c" || return 1
	detail "volume=listed"

	# The child outlives its source and survives its own stop/start.
	ck "stop source" incus stop k7d-acc-kf || return 1
	ck "delete source" incus delete k7d-acc-kf || return 1
	ck "child after source delete" incus exec k7d-acc-kf-c -- cat /root/k7d-acc-child || return 1
	ck "stop child" incus stop k7d-acc-kf-c || return 1
	ck "start child" incus start k7d-acc-kf-c || return 1
	ck "child agent after start" wait_agent k7d-acc-kf-c 60 || return 1
	[ "$(incus exec k7d-acc-kf-c -- cat /root/k7d-acc-child)" = child ] || { echo "child marker lost after restart"; return 1; }
	detail "child_after_source_delete=ok"

	# A QEMU VM can't fork and nothing is created.
	fails "QEMU fork" incus fork k7d-acc-qv k7d-acc-qv-c || return 1
	err_has 'not supported\|isn.t supported' || return 1
	ck "no QEMU child" no_instance k7d-acc-qv-c || return 1
	ck "no QEMU child volume" no_volume k7d-acc-qv-c || return 1
	ck "QEMU VM unaffected" want_status k7d-acc-qv RUNNING || return 1
	detail "qemu_fork=501"
}

# Cancelling a fork after k7d forked the VM leaves no instance, volume or VM behind.
case_k7d_fork_cancel() {
	local before op pid
	before="$(k7d_vm_count)"
	mkdir -p "${FAULT_DIR}"
	echo 30 >"${FAULT_DIR}/fork-hold-after-daemon"
	incus fork k7d-acc-kr k7d-acc-x >"${TMP}/fork.out" 2>&1 &
	pid=$!
	op=""
	for _ in $(seq 1 100); do
		op="$(incus operation list -f csv | awk -F, '/Forking instance/ && /RUNNING/ {print $1; exit}')"
		[ -n "${op}" ] && [ "$(k7d_vm_count)" -gt "${before}" ] && break
		sleep 0.1
	done
	[ -n "${op}" ] || { echo "no running fork operation"; rm -f "${FAULT_DIR}/fork-hold-after-daemon"; return 1; }
	ck "cancel" incus operation delete "${op}" || { rm -f "${FAULT_DIR}/fork-hold-after-daemon"; return 1; }
	wait "${pid}"
	rm -f "${FAULT_DIR}/fork-hold-after-daemon"
	ck "no child" no_instance k7d-acc-x || return 1
	ck "no child volume" no_volume k7d-acc-x || return 1
	[ "$(k7d_vm_count)" -eq "${before}" ] || { echo "k7d VMs: before=${before} after=$(k7d_vm_count)"; return 1; }
	[ "$(pending_forks)" -eq 0 ] || { echo "pending fork records remain"; return 1; }
	ck "source healthy" incus exec k7d-acc-kr -- true || return 1
	detail "cancel=clean op=${op:0:8}"
}

# incusd dies after k7d forks and before Incus registers the child; after the restart a retry
# leaves exactly one child and a healthy parent.
case_k7d_fork_retry() {
	local before pid_before ram count
	ram="retry-$$-${RANDOM}"
	ck "RAM value" incus exec k7d-acc-kr -- sh -c "echo ${ram} > /dev/shm/k7d-acc-ram" || return 1
	before="$(k7d_vm_count)"
	pid_before="$(pidof incusd)"
	mkdir -p "${FAULT_DIR}"
	touch "${FAULT_DIR}/fork-after-daemon"
	fails "fork dies with incusd" incus fork k7d-acc-kr k7d-acc-kr-c || { rm -f "${FAULT_DIR}/fork-after-daemon"; return 1; }
	rm -f "${FAULT_DIR}/fork-after-daemon"
	# systemd restarts incusd (Restart=on-failure); wait for the new process.
	for _ in $(seq 1 120); do
		[ -n "$(pidof incusd)" ] && [ "$(pidof incusd)" != "${pid_before}" ] && break
		sleep 0.5
	done
	[ "$(pidof incusd)" != "${pid_before}" ] || { echo "incusd didn't restart"; return 1; }
	ck "incusd back" wait_incus || return 1
	ck "no child registered" no_instance k7d-acc-kr-c || return 1
	[ "$(k7d_vm_count)" -eq "${before}" ] || { echo "orphan VM not reclaimed: before=${before} after=$(k7d_vm_count)"; return 1; }
	[ "$(pending_forks)" -eq 0 ] || { echo "pending fork records remain"; return 1; }
	detail "crash=after-daemon reconcile=orphan-stopped"

	ck "retry" incus fork k7d-acc-kr k7d-acc-kr-c || return 1
	ck "child agent" wait_agent k7d-acc-kr-c 30 || return 1
	count="$(incus list -f csv -c n | grep -cx k7d-acc-kr-c)"
	[ "${count}" -eq 1 ] || { echo "children: ${count}"; return 1; }
	[ "$(k7d_vm_count)" -eq $((before + 1)) ] || { echo "k7d VMs after retry: $(k7d_vm_count), want $((before + 1))"; return 1; }
	ck "child in k7d" k7d_has_sandbox "$(sandbox_of k7d-acc-kr-c)" || return 1
	[ "$(incus exec k7d-acc-kr-c -- cat /dev/shm/k7d-acc-ram)" = "${ram}" ] || { echo "child lacks RAM value"; return 1; }
	[ "$(incus exec k7d-acc-kr -- cat /dev/shm/k7d-acc-ram)" = "${ram}" ] || { echo "parent lost RAM value"; return 1; }
	ck "parent RUNNING" want_status k7d-acc-kr RUNNING || return 1
	detail "children=1 parent=healthy"
}

# With QEMU unavailable the VM type stays operational through k7d; a VM without vm.driver
# (default qemu) is refused and nothing is left behind.
case_vmm_registry_default_missing() {
	local d
	incus delete -f k7d-acc-qv >/dev/null 2>&1
	ck "hide QEMU" mount --bind /bin/false /usr/bin/qemu-system-x86_64 || return 1
	ck "restart incusd" restart_incus || { umount /usr/bin/qemu-system-x86_64; return 1; }
	d="$(drivers)"
	detail "drivers=\"${d}\""
	if echo "${d}" | grep -q qemu; then
		echo "qemu still listed: ${d}"
		umount /usr/bin/qemu-system-x86_64
		restart_incus
		return 1
	fi
	fails "default driver missing" incus init "${QEMU_IMAGE}" k7d-acc-x --vm
	local rc=$?
	if [ "${rc}" -eq 0 ]; then
		err_has 'qemu' && ck "no instance" no_instance k7d-acc-x && ck "no volume" no_volume k7d-acc-x
		rc=$?
	fi
	if [ "${rc}" -eq 0 ]; then
		launch_k7d k7d-acc-x >>"${TMP}/ck.log" 2>&1 && wait_agent k7d-acc-x 60
		rc=$?
		incus delete -f k7d-acc-x >/dev/null 2>&1
		[ "${rc}" -eq 0 ] || echo "k7d launch failed with QEMU hidden"
	fi
	umount /usr/bin/qemu-system-x86_64
	ck "restart incusd" restart_incus || return 1
	[ "${rc}" -eq 0 ] || return 1
	echo "$(drivers)" | grep -q qemu || { echo "qemu not back"; return 1; }
	detail "qemu_default=rejected k7d=launched"
}

# With k7d unavailable a k7d VM is refused, nothing is left behind and no warning is raised.
case_k7d_no_backend() {
	local d warnings_before warnings_after
	for n in "${CREATED[@]}"; do
		incus delete -f "${n}" >/dev/null 2>&1 || true
	done
	warnings_before="$(incus warning list -f csv | grep -ci k7d || true)"
	ck "stop k7d" systemctl stop k7d.service || return 1
	ck "restart incusd" restart_incus || { systemctl start k7d.service; return 1; }
	d="$(drivers)"
	detail "drivers=\"${d}\""
	local rc=0
	if echo "${d}" | grep -q k7d; then
		echo "k7d still listed: ${d}"
		rc=1
	fi
	if [ "${rc}" -eq 0 ]; then
		fails "k7d unavailable" incus init "${K7D_IMAGE}" k7d-acc-x --vm -c vm.driver=k7d && err_has 'k7d' && ck "no instance" no_instance k7d-acc-x && ck "no volume" no_volume k7d-acc-x
		rc=$?
	fi
	warnings_after="$(incus warning list -f csv | grep -ci k7d || true)"
	if [ "${rc}" -eq 0 ] && [ "${warnings_after}" -gt "${warnings_before}" ]; then
		echo "a k7d warning was raised"
		rc=1
	fi
	ck "start k7d" systemctl start k7d.service || return 1
	ck "restart incusd" restart_incus || return 1
	[ "${rc}" -eq 0 ] || return 1
	echo "$(drivers)" | grep -q k7d || { echo "k7d not back"; return 1; }
	detail "k7d=rejected warning=none restored=yes"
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
echo "INFO server=${server} client=${client_bin} server_bin=${server_bin} revision=\"${revision}\" k7d=$(k7c '{"op":"ping"}' | jq -r .version)"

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

fixture_k7d() { launch_k7d "$1" && wait_agent "$1" 90; }
fixture_qemu() { incus launch "${QEMU_IMAGE}" "$1" --vm -c limits.memory=1GiB -c security.secureboot=false && wait_agent "$1" 110; }

need vmm-registry-both k7d-dispatch vmm-registry-immutable k7d-authorization && fixture k7d-acc-kv fixture_k7d k7d-acc-kv &
need vmm-registry-both k7d-dispatch k7d-live-fork && fixture k7d-acc-qv fixture_qemu k7d-acc-qv &
need k7d-live-fork && fixture k7d-acc-kf fixture_k7d k7d-acc-kf &
need k7d-fork-cancel k7d-fork-retry && fixture k7d-acc-kr fixture_k7d k7d-acc-kr &
wait

for c in "${CASES[@]}"; do
	run_case "${c}"
done

if [ "${FAILS}" -gt 0 ]; then
	echo "acceptance-phase1: ${FAILS} of ${TOTAL} cases failed"
	exit 1
fi
echo "acceptance-phase1: ${TOTAL} of ${TOTAL} cases passed"
