#!/bin/bash
# Cluster acceptance suite for the k7d VM driver: per-member driver
# advertisement and placement, stopped moves between members with separate
# storage, interrupted moves, and profile checks across members. Run as root
# inside lab VM A, the inner cluster's bootstrap member.
#
# Usage: scripts/k7d-lab/acceptance-cluster.sh [case-id ...]
#
# The inner cluster has two members, A (K7D_MEMBER_A, default k7d-lab-a) and
# B (K7D_MEMBER_B, default k7d-lab-b at K7D_B_IP, default 10.77.70.154), each
# with its own local `lab` dir pool; `make -C scripts/k7d-lab cluster` forms it.
# The script reaches B over root ssh for B-local checks and for stopping k7d or
# incusd there. When K7D_EXPECT_SERVER is set, A's environment.server_name must
# match it before anything is created. K7D_IMAGE names the k7d image (default
# ubuntu-24.04-k7d-s). Every instance, profile and project this script creates
# is named k7d-acc-* and is deleted on exit; B's k7d and incusd are left
# running.
#
# Fixtures (stopped source instances on A and the k7d image cached on B) are
# provisioned first and reported on FIXTURE lines; their time isn't part of
# any case. Each case prints one `PASS|FAIL <case-id> <detail>` line and fails
# when it runs past 120 seconds. The script exits 1 when any case fails.
set -u

K7D_IMAGE="${K7D_IMAGE:-ubuntu-24.04-k7d-s}"
A="${K7D_MEMBER_A:-k7d-lab-a}"
B="${K7D_MEMBER_B:-k7d-lab-b}"
B_IP="${K7D_B_IP:-10.77.70.154}"
POOL="${POOL:-lab}"
ROOT_SIZE="${ROOT_SIZE:-4200MiB}"
POOL_DIR="/var/lib/incus/storage-pools/${POOL}"
LIM="k7d-acc-lim"
PROF="k7d-acc-cprof"
CASE_LIMIT=120

ALL_CASES=(k7d-placement k7d-stopped-move k7d-move-retry vmm-registry-travels k7d-cluster-profile)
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

detail() { printf '%s ' "$*" >>"${TMP}/detail"; }

ck() {
	local desc="$1"
	shift
	if ! "$@" >>"${TMP}/ck.log" 2>&1; then
		echo "check failed: ${desc}"
		tail -5 "${TMP}/ck.log" | sed 's/^/      /'
		return 1
	fi
}

fails() {
	local desc="$1"
	shift
	if "$@" >"${TMP}/err" 2>&1; then
		echo "check failed: ${desc} (the command succeeded)"
		return 1
	fi
}

err_has() {
	if ! grep -qi -- "$1" "${TMP}/err"; then
		echo "check failed: error output lacks \"$1\":"
		sed 's/^/      /' "${TMP}/err"
		return 1
	fi
}

eq() {
	if [ "$2" != "$3" ]; then
		echo "check failed: ${1}: got \"$2\", want \"$3\""
		return 1
	fi
}

# onb <command string>: run a command as root on member B.
onb() { ssh -n -o BatchMode=yes -o ConnectTimeout=5 "root@${B_IP}" "$@"; }

# on <member> <command string>: run a command on member A (locally) or B.
on() {
	local m="$1"
	shift
	if [ "${m}" = "${A}" ]; then
		bash -c "$*"
	else
		onb "$*"
	fi
}

no_instance() { ! incus info "$@" >/dev/null 2>&1; }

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

cfg() {
	local n="$1" key="$2"
	shift 2
	incus config get "${n}" "${key}" "$@"
}

location() { incus list "^$1\$" -f csv -c L "${@:2}"; }

drivers_of() { incus query "/1.0?target=$1" | jq -r .environment.driver; }

guest_digest() { incus exec "$1" "${@:2}" -- sha256sum /root/k7d-data | awk '{print $1}'; }

# vol_dir <member> <instance>: the instance volume's directory exists on that member.
vol_dir() { on "$1" "test -e ${POOL_DIR}/virtual-machines/$2"; }

# boot_digest <member> <instance>: digests of the instance's kernel and kernel command line on a member.
boot_digest() { on "$1" "cat ${POOL_DIR}/virtual-machines/$2/boot/vmlinuz ${POOL_DIR}/virtual-machines/$2/boot/cmdline | sha256sum | cut -c1-16"; }

# volume_locations <instance>: the members holding a volume of that name, comma separated.
volume_locations() {
	incus storage volume list "${POOL}" -f csv -c tnL | awk -F, -v n="$1" '$1 == "virtual-machine" && $2 == n {print $3}' | sort | paste -sd,
}

# k7d_booted_on <member> <instance>: the instance runs through k7d on that member and no QEMU runs it.
k7d_booted_on() {
	local m="$1" n="$2" vmid
	vmid="$(cfg "${n}" volatile.k7d.vm_id)"
	[ -n "${vmid}" ] || { echo "${n}: no k7d VM recorded"; return 1; }
	eq "${n} location" "$(location "${n}")" "${m}" || return 1
	if on "${m}" "pgrep -f 'qemu-system.*${n}'" >/dev/null; then
		echo "${n}: a QEMU process runs on ${m}"
		return 1
	fi
}

# set_k7d <member> on|off: start or stop k7d on a member and restart its incusd, which probes its
# drivers at start.
set_k7d() {
	local m="$1" action=start
	[ "$2" = off ] && action=stop
	on "${m}" "systemctl ${action} k7d.service && sleep 1 && systemctl restart incus-k7d.service && incus admin waitready --timeout=60" >/dev/null || return 1
	for _ in $(seq 1 120); do
		[ "$(incus cluster list -f csv -c ns | grep "^${m},")" = "${m},ONLINE" ] && incus query "/1.0?target=${m}" >/dev/null 2>&1 && return 0
		sleep 0.5
	done
	echo "${m} isn't ONLINE and ready"
	return 1
}

launch_k7d() { incus launch -q "${K7D_IMAGE}" "$@" --vm -c vm.driver=k7d -c limits.memory=1GiB -d "root,size=${ROOT_SIZE}"; }
init_k7d() { incus init -q "${K7D_IMAGE}" "$@" --vm -c vm.driver=k7d -c limits.memory=1GiB -d "root,size=${ROOT_SIZE}"; }

CREATED=(k7d-acc-p0 k7d-acc-mv k7d-acc-mr k7d-acc-p1 k7d-acc-p2 k7d-acc-p3 k7d-acc-q1 k7d-acc-tc k7d-acc-pr k7d-acc-warm)

cleanup() {
	on "${B}" "systemctl is-active -q k7d.service" || set_k7d "${B}" on >/dev/null 2>&1
	for n in "${CREATED[@]}"; do
		incus delete -f "${n}" >/dev/null 2>&1 || true
	done
	for n in k7d-acc-l1 k7d-acc-l2 k7d-acc-l3; do
		incus delete -f --project "${LIM}" "${n}" >/dev/null 2>&1 || true
	done
	incus project delete "${LIM}" >/dev/null 2>&1 || true
	incus profile delete "${PROF}" >/dev/null 2>&1 || true
	rm -rf "${TMP}"
}
trap cleanup EXIT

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
		sed 's/^/    | /' "${TMP}/case.log" | tail -30
		FAILS=$((FAILS + 1))
	fi
	progress "${id}"
}

# ---------------------------------------------------------------------------
# Cases
# ---------------------------------------------------------------------------

# Members advertise their operational drivers; a k7d instance lands only on a capable member,
# an explicit target without k7d is refused before anything is created or transferred, and
# project limits hold.
case_k7d_placement() {
	local n
	eq "A drivers" "$(drivers_of "${A}")" "k7d | lxc | qemu" || return 1
	eq "B drivers" "$(drivers_of "${B}")" "k7d | lxc | qemu" || return 1

	# B loses k7d.
	ck "stop k7d on B" set_k7d "${B}" off || return 1
	eq "B drivers without k7d" "$(drivers_of "${B}")" "lxc | qemu" || return 1
	detail "advertised=A:k7d,lxc,qemu B:lxc,qemu"

	# A holds more instances than B, so default placement prefers B: a default-driver VM goes
	# to B, the k7d instance to A.
	ck "filler on A" incus init --empty --vm k7d-acc-p0 --target "${A}" -q || return 1
	ck "QEMU VM placed" incus init --empty --vm k7d-acc-q1 -q || return 1
	eq "QEMU VM location" "$(location k7d-acc-q1)" "${B}" || return 1
	ck "delete QEMU VM" incus delete k7d-acc-q1 || return 1
	ck "k7d placed" init_k7d k7d-acc-p1 || return 1
	eq "k7d location" "$(location k7d-acc-p1)" "${A}" || return 1

	# An explicit target without k7d is refused before anything exists there.
	fails "k7d targeted at B" init_k7d k7d-acc-p2 --target "${B}" || return 1
	err_has "no operational \"k7d\" instance driver" || return 1
	ck "no instance" no_instance k7d-acc-p2 || return 1
	eq "volumes of the refused instance" "$(volume_locations k7d-acc-p2)" "" || return 1
	fails "move to B" incus move k7d-acc-p1 --target "${B}" || return 1
	err_has "no operational \"k7d\" instance driver" || return 1
	eq "location after refused move" "$(location k7d-acc-p1)" "${A}" || return 1
	if onb "test -e ${POOL_DIR}/virtual-machines/k7d-acc-p1"; then echo "a volume of the refused move exists on B"; return 1; fi
	detail "untargeted=A targeted_B=refused move_B=refused"

	# B gets k7d back and takes the next k7d instance.
	ck "start k7d on B" set_k7d "${B}" on || return 1
	eq "B drivers with k7d" "$(drivers_of "${B}")" "k7d | lxc | qemu" || return 1
	ck "k7d placed after restore" init_k7d k7d-acc-p3 || return 1
	eq "k7d location after restore" "$(location k7d-acc-p3)" "${B}" || return 1
	ck "delete placed" incus delete k7d-acc-p0 k7d-acc-p1 k7d-acc-p3 || return 1
	detail "restored=B"

	# Project limits hold for k7d placement, targeted or not.
	ck "limited project" incus project create "${LIM}" -c features.images=false -c features.profiles=false -c limits.instances=1 -c limits.memory=1GiB || return 1
	ck "first in limit" init_k7d k7d-acc-l1 --project "${LIM}" --target "${B}" || return 1
	fails "second over instance limit" init_k7d k7d-acc-l2 --project "${LIM}" || return 1
	err_has "maximum number of instances" || return 1
	fails "second over instance limit, targeted" init_k7d k7d-acc-l2 --project "${LIM}" --target "${A}" || return 1
	err_has "maximum number of instances" || return 1
	ck "delete first" incus delete k7d-acc-l1 --project "${LIM}" || return 1
	fails "over memory limit" incus init -q "${K7D_IMAGE}" k7d-acc-l3 --project "${LIM}" --vm -c vm.driver=k7d -c limits.memory=2GiB -d "root,size=${ROOT_SIZE}" || return 1
	err_has "limit" || return 1
	n="$(incus list --project "${LIM}" -f csv -c n | wc -l)"
	eq "instances in the limited project" "${n}" "0" || return 1
	detail "limits.instances=held limits.memory=held"
}

# A stopped VM on A moves to B with its identity, driver, boot files and data, and runs there.
case_k7d_stopped_move() {
	local n=k7d-acc-mv uuid sandbox boot
	eq "fixture location" "$(location "${n}")" "${A}" || return 1
	uuid="$(cfg "${n}" volatile.uuid)"
	sandbox="$(cfg "${n}" volatile.k7d.sandbox_id)"
	boot="$(boot_digest "${A}" "${n}")"
	ck "move to B" incus move "${n}" --target "${B}" || return 1
	eq "location" "$(location "${n}")" "${B}" || return 1
	eq "uuid" "$(cfg "${n}" volatile.uuid)" "${uuid}" || return 1
	eq "sandbox" "$(cfg "${n}" volatile.k7d.sandbox_id)" "${sandbox}" || return 1
	eq "vm.driver" "$(cfg "${n}" vm.driver)" "k7d" || return 1
	eq "boot files on B" "$(boot_digest "${B}" "${n}")" "${boot}" || return 1
	ck "no volume left on A" bash -c "! test -e ${POOL_DIR}/virtual-machines/${n}" || return 1
	eq "volume location" "$(volume_locations "${n}")" "${B}" || return 1
	ck "start on B" incus start "${n}" || return 1
	ck "agent on B" wait_agent "${n}" 60 || return 1
	eq "data digest" "$(guest_digest "${n}")" "$(cat "${TMP}/mv.digest")" || return 1
	eq "guest exec" "$(incus exec "${n}" -- sh -c 'echo ok-$(nproc)')" "ok-1" || return 1
	ck "runs through k7d on B" k7d_booted_on "${B}" "${n}" || return 1
	detail "location=${B} uuid=kept sandbox=${sandbox:0:10} boot=${boot} digest=match exec=ok"
}

# A move interrupted by the target's incusd dying leaves the source authoritative and healthy;
# the retry reclaims the partial volume and ends with one instance on B.
case_k7d_move_retry() {
	local n=k7d-acc-mr pid
	eq "fixture location" "$(location "${n}")" "${A}" || return 1
	incus move "${n}" --target "${B}" >"${TMP}/move.log" 2>&1 &
	pid=$!
	for _ in $(seq 1 300); do
		onb "test -e ${POOL_DIR}/virtual-machines/${n}/root.img" && break
		sleep 0.2
	done
	sleep 2
	ck "kill incusd on B" onb 'kill -9 $(systemctl show -p MainPID --value incus-k7d.service)' || return 1
	wait "${pid}"
	local rc=$?
	[ "${rc}" -ne 0 ] || { echo "the interrupted move succeeded"; return 1; }
	ck "B back" onb "for i in \$(seq 1 120); do incus admin waitready --timeout=60 && exit 0; sleep 0.5; done; exit 1" || return 1
	eq "location after interruption" "$(location "${n}")" "${A}" || return 1
	eq "instances named ${n}" "$(incus list -f csv -c n | grep -cx "${n}")" "1" || return 1
	ck "partial volume left on B" onb "test -e ${POOL_DIR}/virtual-machines/${n}" || return 1
	ck "source start" incus start "${n}" || return 1
	ck "source agent" wait_agent "${n}" 60 || return 1
	eq "source digest" "$(guest_digest "${n}")" "$(cat "${TMP}/mr.digest")" || return 1
	ck "source stop" incus stop "${n}" || return 1
	detail "interrupted=source-healthy,partial-on-B"

	ck "retry move" incus move "${n}" --target "${B}" || return 1
	eq "location after retry" "$(location "${n}")" "${B}" || return 1
	eq "instances named ${n} after retry" "$(incus list -f csv -c n | grep -cx "${n}")" "1" || return 1
	eq "volume locations after retry" "$(volume_locations "${n}")" "${B}" || return 1
	ck "no volume left on A" bash -c "! test -e ${POOL_DIR}/virtual-machines/${n}" || return 1
	ck "no marker on B" onb "! test -e /var/lib/incus/storage-incoming/${POOL}_${n}" || return 1
	ck "reclaim logged on B" onb "grep -q 'Reclaimed the volume of an interrupted instance transfer.*instance=${n}' /var/log/incus/incusd.log" || return 1
	ck "start on B" incus start "${n}" || return 1
	ck "agent on B" wait_agent "${n}" 60 || return 1
	eq "digest on B" "$(guest_digest "${n}")" "$(cat "${TMP}/mr.digest")" || return 1
	ck "runs through k7d on B" k7d_booted_on "${B}" "${n}" || return 1
	detail "retry=1-instance-on-B,booted"
}

# A copy to the other member and a moved instance select k7d there.
case_vmm_registry_travels() {
	local src=k7d-acc-mv n=k7d-acc-tc from to
	from="$(location "${src}")"
	to="${A}"
	[ "${from}" = "${A}" ] && to="${B}"
	ck "stop source" bash -c "incus stop ${src} 2>/dev/null; true" || return 1
	eq "source vm.driver" "$(cfg "${src}" vm.driver)" "k7d" || return 1
	ck "copy across members" incus copy "${src}" "${n}" --target "${to}" || return 1
	eq "copy location" "$(location "${n}")" "${to}" || return 1
	eq "copy vm.driver" "$(cfg "${n}" vm.driver)" "k7d" || return 1
	ck "start copy" incus start "${n}" || return 1
	ck "copy agent" wait_agent "${n}" 60 || return 1
	ck "copy runs through k7d" k7d_booted_on "${to}" "${n}" || return 1
	ck "delete copy" incus delete -f "${n}" || return 1
	detail "copy:${from}->${to}=k7d moved=${from}:k7d"
}

# A profile change that a k7d instance on the other member refuses is refused before it is
# saved; accepted changes reach that instance.
case_k7d_cluster_profile() {
	local n=k7d-acc-pr before
	ck "profile" incus profile create "${PROF}" || return 1
	ck "profile memory" incus profile set "${PROF}" limits.memory=1GiB || return 1
	ck "launch on B" incus launch -q "${K7D_IMAGE}" "${n}" --vm -c vm.driver=k7d -p default -p "${PROF}" -d "root,size=${ROOT_SIZE}" --target "${B}" || return 1
	eq "instance location" "$(location "${n}")" "${B}" || return 1
	ck "agent" wait_agent "${n}" 60 || return 1
	before="$(incus profile show "${PROF}")"
	fails "live memory change through the profile" incus profile set "${PROF}" limits.memory=2GiB || return 1
	err_has "${n}" || return 1
	eq "profile after refusal" "$(incus profile show "${PROF}")" "${before}" || return 1
	eq "instance memory after refusal" "$(incus config get "${n}" limits.memory --expanded)" "1GiB" || return 1
	ck "accepted live key" incus profile set "${PROF}" user.k7d-acc=yes || return 1
	eq "instance sees the accepted key" "$(incus config get "${n}" user.k7d-acc --expanded)" "yes" || return 1
	ck "stop instance" incus stop "${n}" || return 1
	ck "stopped memory change" incus profile set "${PROF}" limits.memory=1536MiB || return 1
	ck "start instance" incus start "${n}" || return 1
	ck "agent after change" wait_agent "${n}" 60 || return 1
	local mem
	mem="$(incus exec "${n}" -- awk '/^MemTotal:/ {print int($2 / 1024)}' /proc/meminfo)"
	[ "${mem}" -le 1536 ] && [ "${mem}" -ge 1300 ] || { echo "guest memory ${mem} MiB after the profile change"; return 1; }
	ck "delete instance" incus delete -f "${n}" || return 1
	detail "running_refused=yes profile=unchanged live_key=accepted stopped_change=applied mem_mib=${mem}"
}

# ---------------------------------------------------------------------------
# Preflight and fixtures
# ---------------------------------------------------------------------------

server="$(incus query /1.0 | jq -r .environment.server_name)"
if [ -n "${K7D_EXPECT_SERVER:-}" ] && [ "${server}" != "${K7D_EXPECT_SERVER}" ]; then
	echo "FAIL preflight server is ${server}, expected ${K7D_EXPECT_SERVER}"
	exit 1
fi

if [ "$(incus query /1.0 | jq -r .environment.server_clustered)" != true ]; then
	echo "FAIL preflight ${server} isn't clustered (run make -C scripts/k7d-lab cluster)"
	exit 1
fi

members="$(incus cluster list -f csv -c ns | sort | paste -sd' ')"
if [ "${members}" != "${A},ONLINE ${B},ONLINE" ]; then
	echo "FAIL preflight cluster members are \"${members}\", expected ${A} and ${B} ONLINE"
	exit 1
fi

if [ "$(onb hostname 2>/dev/null)" != "${B}" ]; then
	echo "FAIL preflight root ssh to ${B} at ${B_IP} doesn't reach ${B}"
	exit 1
fi

rev_a="$(cat /opt/incus-k7d/REVISION 2>/dev/null)"
rev_b="$(onb cat /opt/incus-k7d/REVISION 2>/dev/null)"
if [ "${rev_a}" != "${rev_b}" ]; then
	echo "FAIL preflight members run different builds: A \"${rev_a}\", B \"${rev_b}\""
	exit 1
fi
echo "INFO server=${server} members=\"${members}\" revision=\"${rev_a}\""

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

# fixture_source <instance> <digest file>: a stopped k7d instance on A with a 16 MiB random data file.
fixture_source() {
	launch_k7d "$1" --target "${A}" || return 1
	wait_agent "$1" 90 || return 1
	incus exec "$1" -- sh -c 'head -c 16777216 /dev/urandom >/root/k7d-data; sync' || return 1
	guest_digest "$1" >"$2" || return 1
	incus stop "$1"
}

# The k7d image is cached on B, so placement cases don't time an image transfer.
fixture_warm_b() {
	init_k7d k7d-acc-warm --target "${B}" && incus delete k7d-acc-warm
}

fixture k7d-acc-warm fixture_warm_b
need k7d-stopped-move vmm-registry-travels && fixture k7d-acc-mv fixture_source k7d-acc-mv "${TMP}/mv.digest"
need k7d-move-retry && fixture k7d-acc-mr fixture_source k7d-acc-mr "${TMP}/mr.digest"

for c in "${CASES[@]}"; do
	run_case "${c}"
done

if [ "${FAILS}" -gt 0 ]; then
	echo "acceptance-cluster: ${FAILS} of ${TOTAL} cases failed"
	exit 1
fi
echo "acceptance-cluster: ${TOTAL} of ${TOTAL} cases passed"
