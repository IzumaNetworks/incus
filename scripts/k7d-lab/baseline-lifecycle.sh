#!/bin/bash
# Lifecycle check for one LXC container and one QEMU VM on an Incus server.
#
# Usage: scripts/k7d-lab/baseline-lifecycle.sh [lxc|qemu ...]
#
# Runs against the `incus` client's default remote, or INCUS_REMOTE when set.
# When K7D_EXPECT_SERVER is set, the server's environment.server_name must
# match it before anything is created. IMAGE selects the image
# (default images:ubuntu/24.04). Every instance this script creates is named
# k7d-bl-<driver>-<pid> and is deleted on exit.
#
# Prints one `PASS|FAIL <driver> <operation> <seconds>` line per operation and
# exits 1 when any operation fails.
set -u

IMAGE="${IMAGE:-images:ubuntu/24.04}"
REMOTE="${INCUS_REMOTE:-}"
PFX="${REMOTE:+${REMOTE}:}"
DRIVERS=("$@")
[ "$#" -eq 0 ] && DRIVERS=(lxc qemu)
TMP="$(mktemp -d)"
FAILS=0
DONE=0
CREATED=()

ops_for() {
	if [ "$1" = qemu ]; then echo 15; else echo 12; fi
}
TOTAL=0
for d in "${DRIVERS[@]}"; do TOTAL=$((TOTAL + $(ops_for "$d"))); done

cleanup() {
	for n in "${CREATED[@]}"; do
		incus delete -f "${PFX}${n}" >/dev/null 2>&1 || true
	done
	rm -rf "${TMP}"
}
trap cleanup EXIT

now() { date +%s.%N; }

progress() {
	printf '##ITERATE-PROGRESS## {"done":%d,"total":%d,"message":"%s"}\n' "${DONE}" "${TOTAL}" "$1"
}

# op <driver> <operation> <function> [args...]
op() {
	local drv="$1" name="$2" t0 t1 rc
	shift 2
	t0="$(now)"
	"$@" >"${TMP}/last.log" 2>&1
	rc=$?
	t1="$(now)"
	DONE=$((DONE + 1))
	if [ "${rc}" -eq 0 ]; then
		printf 'PASS %s %s %.1f\n' "${drv}" "${name}" "$(echo "${t1} - ${t0}" | bc)"
	else
		printf 'FAIL %s %s %.1f\n' "${drv}" "${name}" "$(echo "${t1} - ${t0}" | bc)"
		sed 's/^/    | /' "${TMP}/last.log" | tail -15
		FAILS=$((FAILS + 1))
	fi
	progress "${drv} ${name}"
	return "${rc}"
}

wait_ready() {
	local n="$1"
	for _ in $(seq 1 180); do
		incus exec "${PFX}${n}" -- true >/dev/null 2>&1 && return 0
		sleep 1
	done
	echo "instance ${n} did not accept exec within 180s"
	return 1
}

wait_status() {
	local n="$1" want="$2"
	for _ in $(seq 1 120); do
		[ "$(incus list "${PFX}${n}" -f csv -c s 2>/dev/null)" = "${want}" ] && return 0
		sleep 1
	done
	echo "instance ${n} is not ${want}: $(incus list "${PFX}${n}" -f csv -c s)"
	return 1
}

do_launch() {
	local n="$1" drv="$2"
	if [ "${drv}" = qemu ]; then
		incus launch "${IMAGE}" "${PFX}${n}" --vm -c limits.cpu=2 -c limits.memory=2GiB || return 1
	else
		incus launch "${IMAGE}" "${PFX}${n}" || return 1
	fi
	wait_ready "${n}"
}

do_list() {
	local out
	out="$(incus list "${PFX}${1}" -f csv -c nst)" || return 1
	echo "${out}"
	echo "${out}" | grep -q "^${1},RUNNING,$2"
}

do_info() {
	local out
	out="$(incus info "${PFX}${1}")" || return 1
	echo "${out}" | head -8
	echo "${out}" | grep -q '^Status: RUNNING' && echo "${out}" | grep -q "^Type: $2"
}

do_exec() {
	local out rc
	out="$(incus exec "${PFX}${1}" -- sh -c 'echo out-marker; echo err-marker >&2; exit 7' 2>"${TMP}/err")"
	rc=$?
	echo "rc=${rc} stdout=${out} stderr=$(cat "${TMP}/err")"
	[ "${rc}" -eq 7 ] && [ "${out}" = out-marker ] && grep -q err-marker "${TMP}/err" || return 1
	out="$(incus exec "${PFX}${1}" -- sh -c '. /etc/os-release; echo $VERSION_ID')" || return 1
	echo "VERSION_ID=${out}"
	[ "${out}" = 24.04 ]
}

do_file() {
	head -c 3145728 /dev/urandom >"${TMP}/blob"
	incus file push "${TMP}/blob" "${PFX}${1}/root/blob" || return 1
	incus file pull "${PFX}${1}/root/blob" "${TMP}/blob.back" || return 1
	cmp "${TMP}/blob" "${TMP}/blob.back"
}

do_snapshot_create() {
	incus exec "${PFX}${1}" -- sh -c 'echo before >/root/marker && sync' || return 1
	incus snapshot create "${PFX}${1}" snap0 || return 1
	incus snapshot list "${PFX}${1}" -f csv | grep -q '^snap0,'
}

do_snapshot_restore() {
	local out
	incus exec "${PFX}${1}" -- sh -c 'echo after >/root/marker && sync' || return 1
	incus snapshot restore "${PFX}${1}" snap0 || return 1
	wait_ready "${1}" || return 1
	out="$(incus exec "${PFX}${1}" -- cat /root/marker)" || return 1
	echo "marker=${out}"
	[ "${out}" = before ]
}

do_pause() { incus pause "${PFX}${1}" && wait_status "${1}" FROZEN; }
do_resume() { incus resume "${PFX}${1}" && wait_status "${1}" RUNNING && wait_ready "${1}"; }

do_console_log() {
	local out
	out="$(incus console "${PFX}${1}" --show-log)" || return 1
	echo "${out}" | tail -5
	[ -n "${out}" ] && echo "${out}" | grep -qiE 'linux|ubuntu|systemd'
}

do_restart() { incus restart "${PFX}${1}" && wait_status "${1}" RUNNING && wait_ready "${1}"; }
do_stop() { incus stop "${PFX}${1}" && wait_status "${1}" STOPPED; }
do_start() { incus start "${PFX}${1}" && wait_ready "${1}"; }

do_rename() {
	incus rename "${PFX}${1}" "${PFX}${2}" || return 1
	incus list "${PFX}${2}" -f csv -c n | grep -qx "${2}" && ! incus info "${PFX}${1}" >/dev/null 2>&1
}

do_delete() {
	incus delete -f "${PFX}${1}" || return 1
	! incus info "${PFX}${1}" >/dev/null 2>&1
}

# Server identity before any mutation.
SERVER="$(incus query "${PFX}/1.0" | jq -r '.environment | "\(.server_name) \(.server_version) driver=\(.driver) driver_version=\(.driver_version)"')" || {
	echo "FAIL setup server-identity 0"
	exit 1
}
echo "# server ${SERVER}"
echo "# client $(incus version 2>/dev/null | tr '\n' ' ')"
echo "# image ${IMAGE}"
if [ -n "${K7D_EXPECT_SERVER:-}" ] && [ "${SERVER%% *}" != "${K7D_EXPECT_SERVER}" ]; then
	echo "FAIL setup server-identity 0"
	echo "    | expected ${K7D_EXPECT_SERVER}, got ${SERVER%% *}"
	exit 1
fi

for drv in "${DRIVERS[@]}"; do
	n="k7d-bl-${drv}-$$"
	n2="${n}-renamed"
	CREATED+=("${n}" "${n2}")
	if [ "${drv}" = qemu ]; then typ=virtual-machine; ltyp=VIRTUAL-MACHINE; else typ=container; ltyp=CONTAINER; fi

	if ! op "${drv}" launch do_launch "${n}" "${drv}"; then
		echo "# ${drv}: launch failed, skipping its remaining operations"
		continue
	fi
	op "${drv}" list do_list "${n}" "${ltyp}"
	op "${drv}" info do_info "${n}" "${typ}"
	op "${drv}" exec do_exec "${n}"
	op "${drv}" file-push-pull do_file "${n}"
	op "${drv}" snapshot-create do_snapshot_create "${n}"
	op "${drv}" snapshot-restore do_snapshot_restore "${n}"
	if [ "${drv}" = qemu ]; then
		op "${drv}" pause do_pause "${n}"
		op "${drv}" resume do_resume "${n}"
		op "${drv}" console-show-log do_console_log "${n}"
	fi
	op "${drv}" restart do_restart "${n}"
	op "${drv}" stop do_stop "${n}"
	op "${drv}" rename do_rename "${n}" "${n2}"
	op "${drv}" start do_start "${n2}"
	op "${drv}" delete do_delete "${n2}"
done

echo "# result: $((DONE - FAILS)) passed, ${FAILS} failed"
[ "${FAILS}" -eq 0 ]
