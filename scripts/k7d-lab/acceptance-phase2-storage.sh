#!/bin/bash
# Phase 2 acceptance suite for k7d instance storage: named snapshots, copies,
# rebuild, image publication, and portable export and import. Run as root
# inside lab VM A.
#
# Usage: scripts/k7d-lab/acceptance-phase2-storage.sh [case-id ...]
#
# Runs every case, or only the named ones, against the local Incus server.
# When K7D_EXPECT_SERVER is set, the server's environment.server_name must
# match it before anything is created. K7D_IMAGE names the k7d image the
# source instance starts from (default ubuntu-24.04-k7d-s, the k7d image with
# a 4 GiB root file system that build-k7d-image.sh makes with ROOT_FS_SIZE=4G).
# Every instance, image, project and file this script creates is named
# k7d-acc-* and is deleted on exit.
#
# Fixtures (the source instance and its exported backup) are provisioned
# first and reported on FIXTURE lines; their time isn't part of any case. Each
# case prints one `PASS|FAIL <case-id> <detail>` line and fails when it runs
# past 120 seconds. The script exits 1 when any case fails.
set -u

K7D_IMAGE="${K7D_IMAGE:-ubuntu-24.04-k7d-s}"
POOL="${POOL:-lab}"
NETWORK="${NETWORK:-incusbr0}"
ROOT_SIZE="${ROOT_SIZE:-5GiB}"
SRC="k7d-acc-src"
CLEAN="k7d-acc-clean"
PUB="k7d-acc-pub"
WORKDIR="/var/lib/k7d-lab/k7d-acc"
BACKUP="${WORKDIR}/k7d-acc-src.tar"
POOL_DIR="/var/lib/incus/storage-pools/${POOL}"
CASE_LIMIT=120

ALL_CASES=(k7d-snapshot-copy k7d-image-backup k7d-import-retry vmm-registry-travels)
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

# eq <description> <got> <want>
eq() {
	if [ "$2" != "$3" ]; then
		echo "check failed: ${1}: got \"$2\", want \"$3\""
		return 1
	fi
}

no_instance() { ! incus info "$@" >/dev/null 2>&1; }

# volumes <name> [project args]: the number of instance volumes of that name in the pool.
volumes() {
	local name="$1"
	shift
	incus storage volume list "${POOL}" -f csv -c tn "$@" | grep -c "^virtual-machine,${name}$"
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

wait_incus() {
	for _ in $(seq 1 120); do
		incus admin waitready --timeout=60 >/dev/null 2>&1 && return 0
		sleep 0.5
	done
	echo "incusd did not come back within 60s"
	return 1
}

# cfg <instance> <key> [args]: one key of an instance's configuration.
cfg() {
	local n="$1" key="$2"
	shift 2
	incus config get "${n}" "${key}" "$@"
}

# guest_digest <instance> [args]: the sha256 of the data file in the guest.
guest_digest() {
	local n="$1"
	shift
	incus exec "${n}" "$@" -- sha256sum /root/k7d-data | awk '{print $1}'
}

guest_cat() {
	local n="$1" f="$2"
	shift 2
	incus exec "${n}" "$@" -- cat "${f}"
}

# local_config <instance> [args]: the instance's own configuration without volatile keys.
local_config() { incus config show "$@" | grep -v 'volatile\.'; }

# k7d_booted <instance> [args]: the instance runs through k7d (a k7d VM is recorded and no QEMU runs).
k7d_booted() {
	local n="$1" vmid
	shift
	vmid="$(cfg "${n}" volatile.k7d.vm_id "$@")"
	[ -n "${vmid}" ] || { echo "${n}: no k7d VM recorded"; return 1; }
	if pgrep -f "qemu-system.*${n}" >/dev/null; then
		echo "${n}: a QEMU process runs"
		return 1
	fi
}

launch_k7d() { incus launch -q "${K7D_IMAGE}" "$@" --vm -c vm.driver=k7d -c limits.memory=1GiB -d "root,size=${ROOT_SIZE}"; }

CREATED=(k7d-acc-cp k7d-acc-pubvm k7d-acc-tc)

cleanup() {
	for n in "${CREATED[@]}" "${SRC}"; do
		incus delete -f "${n}" >/dev/null 2>&1 || true
	done
	for n in k7d-acc-imp k7d-acc-ti k7d-acc-ri; do
		incus delete -f --project "${CLEAN}" "${n}" >/dev/null 2>&1 || true
	done
	incus image delete "${PUB}" >/dev/null 2>&1 || true
	incus profile delete --project "${CLEAN}" default >/dev/null 2>&1 || true
	incus project delete "${CLEAN}" >/dev/null 2>&1 || true
	rm -rf "${WORKDIR}" "${TMP}"
}
trap cleanup EXIT

# clean_project creates a project with its own image store, profiles and volumes: it holds no image.
clean_project() {
	incus project info "${CLEAN}" >/dev/null 2>&1 && return 0
	incus project create "${CLEAN}" -c features.images=true -c features.profiles=true -c features.storage.volumes=true || return 1
	incus profile device add default root disk path=/ pool="${POOL}" --project "${CLEAN}" >/dev/null || return 1
	incus profile device add default eth0 nic network="${NETWORK}" name=eth0 --project "${CLEAN}" >/dev/null
}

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

# A named snapshot restores overwritten data; saved runtime state is refused; a copy runs next to
# its source with its own disk and network identity; deleting the snapshot removes its volume.
case_k7d_snapshot_copy() {
	local n=k7d-acc-cp snaps want
	ck "source running" wait_agent "${SRC}" 60 || return 1
	ck "write v1" incus exec "${SRC}" -- sh -c 'echo v1 >/root/k7d-snap; sync' || return 1
	ck "snapshot" incus snapshot create "${SRC}" k7d-acc-s1 || return 1
	ck "overwrite v2" incus exec "${SRC}" -- sh -c 'echo v2 >/root/k7d-snap; sync' || return 1

	# Saved runtime state is refused before anything is created.
	fails "stateful snapshot" incus snapshot create "${SRC}" k7d-acc-bad --stateful || return 1
	err_has "runtime state" || return 1
	snaps="$(incus snapshot list "${SRC}" -f csv -c n | paste -sd,)"
	eq "snapshots after refused stateful snapshot" "${snaps}" "k7d-acc-s1" || return 1
	fails "stateful stop" incus stop "${SRC}" --stateful || return 1
	err_has "runtime state" || return 1
	eq "state after refused stateful stop" "$(incus list "${SRC}" -f csv -c s)" "RUNNING" || return 1

	ck "restore" incus snapshot restore "${SRC}" k7d-acc-s1 || return 1
	ck "agent after restore" wait_agent "${SRC}" 60 || return 1
	eq "restored file" "$(guest_cat "${SRC}" /root/k7d-snap)" "v1" || return 1
	eq "restored data digest" "$(guest_digest "${SRC}")" "$(cat "${WORKDIR}/digest")" || return 1
	eq "restored vm.driver" "$(cfg "${SRC}" vm.driver)" "k7d" || return 1
	ck "restored runs through k7d" k7d_booted "${SRC}" || return 1
	detail "restore=v1"

	# An ordinary copy of the running source.
	ck "copy" incus copy "${SRC}" "${n}" || return 1
	ck "start copy" incus start "${n}" || return 1
	ck "copy agent" wait_agent "${n}" 60 || return 1
	eq "copy file" "$(guest_cat "${n}" /root/k7d-snap)" "v1" || return 1
	ck "copy-only write" incus exec "${n}" -- sh -c 'echo copy >/root/k7d-snap; sync' || return 1
	eq "source unchanged" "$(guest_cat "${SRC}" /root/k7d-snap)" "v1" || return 1
	ck "source-only write" incus exec "${SRC}" -- sh -c 'echo source >/root/k7d-only; sync' || return 1
	ck "copy lacks source write" incus exec "${n}" -- test ! -e /root/k7d-only || return 1
	eq "copy vm.driver" "$(cfg "${n}" vm.driver)" "k7d" || return 1
	ck "copy runs through k7d" k7d_booted "${n}" || return 1

	# Distinct identity: UUID, k7d sandbox and private bridge; both guests reach their own gateway.
	local su cu ss cs bridges
	su="$(cfg "${SRC}" volatile.uuid)"
	cu="$(cfg "${n}" volatile.uuid)"
	ss="$(cfg "${SRC}" volatile.k7d.sandbox_id)"
	cs="$(cfg "${n}" volatile.k7d.sandbox_id)"
	[ "${su}" != "${cu}" ] || { echo "copy shares the UUID ${su}"; return 1; }
	[ -n "${cs}" ] && [ "${ss}" != "${cs}" ] || { echo "copy shares the sandbox ${ss}"; return 1; }
	bridges="$(ip -br link | grep -c '^k7-br-')"
	[ "${bridges}" -ge 2 ] || { echo "expected 2 k7d bridges, found ${bridges}"; return 1; }
	eq "both running" "$(incus list "^(${SRC}|${n})$" -f csv -c s | paste -sd,)" "RUNNING,RUNNING" || return 1
	ck "source gateway" incus exec "${SRC}" -- ping -c1 -W2 10.200.0.1 || return 1
	ck "copy gateway" incus exec "${n}" -- ping -c1 -W2 10.200.0.1 || return 1
	want="$(cfg "${n}" volatile.eth0.hwaddr)"
	detail "copy_sandbox=${cs:0:10} source_sandbox=${ss:0:10} bridges=${bridges} copy_mac=${want:-k7d}"

	# Deleting the snapshot and the copy removes their volumes.
	ck "delete snapshot" incus snapshot delete "${SRC}" k7d-acc-s1 || return 1
	eq "snapshots after delete" "$(incus snapshot list "${SRC}" -f csv -c n | wc -l)" "0" || return 1
	eq "snapshot volume after delete" "$(incus storage volume list "${POOL}" -f csv -c n | grep -c "^${SRC}/k7d-acc-s1$")" "0" || return 1
	ck "snapshot dir gone" test ! -e "${POOL_DIR}/virtual-machines-snapshots/${SRC}/k7d-acc-s1" || return 1
	ck "delete copy" incus delete -f "${n}" || return 1
	eq "copy volume after delete" "$(volumes "${n}")" "0" || return 1
	ck "copy dir gone" test ! -e "${POOL_DIR}/virtual-machines/${n}" || return 1
	ck "remove marker" incus exec "${SRC}" -- rm -f /root/k7d-only /root/k7d-snap || return 1
	detail "cleanup=ok"
}

# Publication keeps the k7d boot contract and launches; rebuild replaces the disk and keeps the
# identity; an export imports into a project with no image and boots with the same data and config.
case_k7d_image_backup() {
	local vm=k7d-acc-pubvm fp img uuid sandbox
	ck "source running" wait_agent "${SRC}" 60 || return 1
	ck "stop source" incus stop "${SRC}" || return 1

	# Publish and launch.
	ck "publish" incus publish "${SRC}" --alias "${PUB}" --compression none || return 1
	eq "image vm_driver" "$(incus image get-property "${PUB}" requirements.vm_driver)" "k7d" || return 1
	fp="$(incus image list "${PUB}" -f csv -c F)"
	img="/var/lib/incus/images/${fp}"
	tar -tf "${img}" >"${TMP}/image.list" || { echo "image ${fp} isn't a tarball"; return 1; }
	for f in metadata.yaml boot/vmlinuz boot/cmdline rootfs.img; do
		grep -qx "${f}" "${TMP}/image.list" || { echo "image lacks ${f}"; return 1; }
	done
	eq "image cmdline" "$(tar -xOf "${img}" boot/cmdline)" "$(cat "${POOL_DIR}/virtual-machines/${SRC}/boot/cmdline")" || return 1
	eq "image kernel" "$(tar -xOf "${img}" boot/vmlinuz | sha256sum | cut -c1-16)" "$(sha256sum <"${POOL_DIR}/virtual-machines/${SRC}/boot/vmlinuz" | cut -c1-16)" || return 1
	ck "launch from published image" incus launch -q "${PUB}" "${vm}" --vm -c vm.driver=k7d -c limits.memory=1GiB -d "root,size=${ROOT_SIZE}" || return 1
	ck "published agent" wait_agent "${vm}" 60 || return 1
	eq "published data digest" "$(guest_digest "${vm}")" "$(cat "${WORKDIR}/digest")" || return 1
	eq "published custom file" "$(guest_cat "${vm}" /root/k7d-custom)" "$(cat "${WORKDIR}/custom")" || return 1
	detail "image=${fp:0:12} boot=kernel+cmdline"

	# Rebuild from the nominated image.
	ck "stop published" incus stop "${vm}" || return 1
	uuid="$(cfg "${vm}" volatile.uuid)"
	sandbox="$(cfg "${vm}" volatile.k7d.sandbox_id)"
	fails "rebuild empty" incus rebuild --empty "${vm}" || return 1
	err_has "k7d" || return 1
	ck "rebuild" incus rebuild "${K7D_IMAGE}" "${vm}" || return 1
	eq "rebuilt uuid" "$(cfg "${vm}" volatile.uuid)" "${uuid}" || return 1
	eq "rebuilt sandbox" "$(cfg "${vm}" volatile.k7d.sandbox_id)" "${sandbox}" || return 1
	eq "rebuilt vm.driver" "$(cfg "${vm}" vm.driver)" "k7d" || return 1
	eq "rebuilt base image" "$(cfg "${vm}" volatile.base_image)" "$(incus image list "${K7D_IMAGE}" -f csv -c F)" || return 1
	ck "start rebuilt" incus start "${vm}" || return 1
	ck "rebuilt agent" wait_agent "${vm}" 60 || return 1
	ck "rebuilt disk is the image's" incus exec "${vm}" -- test ! -e /root/k7d-custom || return 1
	ck "delete published vm" incus delete -f "${vm}" || return 1
	detail "rebuild=identity-kept"

	# Export and import into a project that has no image.
	ck "export" incus export "${SRC}" "${WORKDIR}/case.tar" --instance-only --compression none -q || return 1
	tar -tf "${WORKDIR}/case.tar" >"${TMP}/backup.list" || return 1
	for f in backup/index.yaml backup/virtual-machine.img backup/virtual-machine/boot/vmlinuz backup/virtual-machine/boot/cmdline backup/virtual-machine/backup.yaml; do
		grep -qx "${f}" "${TMP}/backup.list" || { echo "backup lacks ${f}"; return 1; }
	done
	ck "clean project" clean_project || return 1
	eq "images in the clean project" "$(incus image list --project "${CLEAN}" -f csv | wc -l)" "0" || return 1
	ck "import" incus import "${WORKDIR}/case.tar" k7d-acc-ri --project "${CLEAN}" -q || return 1
	rm -f "${WORKDIR}/case.tar"
	eq "imported vm.driver" "$(cfg k7d-acc-ri vm.driver --project "${CLEAN}")" "k7d" || return 1
	local_config "${SRC}" >"${TMP}/src.config"
	local_config k7d-acc-ri --project "${CLEAN}" >"${TMP}/imp.config"
	diff -u "${TMP}/src.config" "${TMP}/imp.config" || { echo "imported configuration differs"; return 1; }
	ck "start imported" incus start k7d-acc-ri --project "${CLEAN}" || return 1
	ck "imported agent" wait_agent k7d-acc-ri 60 --project "${CLEAN}" || return 1
	eq "imported data digest" "$(guest_digest k7d-acc-ri --project "${CLEAN}")" "$(cat "${WORKDIR}/digest")" || return 1
	eq "imported custom file" "$(guest_cat k7d-acc-ri /root/k7d-custom --project "${CLEAN}")" "$(cat "${WORKDIR}/custom")" || return 1
	ck "imported runs through k7d" k7d_booted k7d-acc-ri --project "${CLEAN}" || return 1
	eq "images in the clean project after boot" "$(incus image list --project "${CLEAN}" -f csv | wc -l)" "0" || return 1
	ck "delete imported" incus delete -f k7d-acc-ri --project "${CLEAN}" || return 1
	ck "restart source" incus start "${SRC}" || return 1
	detail "export_import=data+config+boot clean_images=0"
}

# An import killed midway leaves nothing that blocks a retry: the retry reclaims the partial
# volume and one valid instance boots. A truncated tarball fails without leaving anything behind.
case_k7d_import_retry() {
	local n=k7d-acc-imp vol marker pid
	vol="${POOL_DIR}/virtual-machines/${CLEAN}_${n}"
	marker="/var/lib/incus/storage-incoming/${POOL}_${CLEAN}_${n}"
	ck "backup fixture" test -s "${BACKUP}" || return 1
	ck "clean project" clean_project || return 1

	# A truncated tarball fails cleanly.
	head -c 400000000 "${BACKUP}" >"${WORKDIR}/truncated.tar"
	fails "truncated import" incus import "${WORKDIR}/truncated.tar" "${n}" --project "${CLEAN}" -q || return 1
	rm -f "${WORKDIR}/truncated.tar"
	ck "no instance after truncated import" no_instance "${n}" --project "${CLEAN}" || return 1
	eq "volumes after truncated import" "$(volumes "${n}" --project "${CLEAN}")" "0" || return 1
	ck "no volume dir after truncated import" test ! -e "${vol}" || return 1
	ck "no marker after truncated import" test ! -e "${marker}" || return 1
	detail "truncated=refused,clean"

	# Kill incusd while the import unpacks.
	incus import "${BACKUP}" "${n}" --project "${CLEAN}" -q >"${TMP}/import.log" 2>&1 &
	pid=$!
	for _ in $(seq 1 600); do
		[ -e "${marker}" ] && [ -e "${vol}" ] && break
		sleep 0.1
	done
	[ -e "${marker}" ] || { echo "the import never started unpacking"; kill "${pid}" 2>/dev/null; return 1; }
	sleep 1
	kill -9 "$(systemctl show -p MainPID --value incus-k7d.service)"
	wait "${pid}" 2>/dev/null
	systemctl start incus-k7d.service >/dev/null 2>&1
	ck "incusd back" wait_incus || return 1
	ck "no instance after interrupted import" no_instance "${n}" --project "${CLEAN}" || return 1
	ck "partial volume left" test -e "${vol}" || return 1
	detail "interrupted=partial-volume-left"

	# The retry reclaims the partial volume and imports once.
	ck "retry import" incus import "${BACKUP}" "${n}" --project "${CLEAN}" -q || return 1
	eq "instances after retry" "$(incus list --project "${CLEAN}" -f csv -c n | grep -cx "${n}")" "1" || return 1
	eq "volumes after retry" "$(volumes "${n}" --project "${CLEAN}")" "1" || return 1
	ck "no marker after retry" test ! -e "${marker}" || return 1
	ck "reclaim logged" grep -q "Reclaimed the volume of an interrupted instance transfer.*instance=${n}" /var/log/incus/incusd.log || return 1
	ck "start imported" incus start "${n}" --project "${CLEAN}" || return 1
	ck "imported agent" wait_agent "${n}" 60 --project "${CLEAN}" || return 1
	eq "imported data digest" "$(guest_digest "${n}" --project "${CLEAN}")" "$(cat "${WORKDIR}/digest")" || return 1
	eq "imported vm.driver" "$(cfg "${n}" vm.driver --project "${CLEAN}")" "k7d" || return 1
	ck "delete imported" incus delete -f "${n}" --project "${CLEAN}" || return 1
	ck "no volume dir after delete" test ! -e "${vol}" || return 1
	detail "retry=1-instance,booted,reclaimed"
}

# Snapshots, copies, restores and imports of a k7d instance select k7d.
case_vmm_registry_travels() {
	local n=k7d-acc-tc
	ck "source running" wait_agent "${SRC}" 60 || return 1
	ck "snapshot" incus snapshot create "${SRC}" k7d-acc-t1 || return 1
	eq "snapshot vm.driver" "$(incus query "/1.0/instances/${SRC}/snapshots/k7d-acc-t1" | jq -r '.config["vm.driver"]')" "k7d" || return 1
	ck "copy from snapshot" incus copy "${SRC}/k7d-acc-t1" "${n}" || return 1
	eq "copy vm.driver" "$(cfg "${n}" vm.driver)" "k7d" || return 1
	ck "start copy" incus start "${n}" || return 1
	ck "copy agent" wait_agent "${n}" 60 || return 1
	ck "copy runs through k7d" k7d_booted "${n}" || return 1
	ck "delete copy" incus delete -f "${n}" || return 1
	ck "restore" incus snapshot restore "${SRC}" k7d-acc-t1 || return 1
	eq "restored vm.driver" "$(cfg "${SRC}" vm.driver)" "k7d" || return 1
	ck "restored agent" wait_agent "${SRC}" 60 || return 1
	ck "restored runs through k7d" k7d_booted "${SRC}" || return 1
	ck "delete snapshot" incus snapshot delete "${SRC}" k7d-acc-t1 || return 1
	ck "backup fixture" test -s "${BACKUP}" || return 1
	ck "clean project" clean_project || return 1
	ck "import" incus import "${BACKUP}" k7d-acc-ti --project "${CLEAN}" -q || return 1
	eq "imported vm.driver" "$(cfg k7d-acc-ti vm.driver --project "${CLEAN}")" "k7d" || return 1
	ck "start imported" incus start k7d-acc-ti --project "${CLEAN}" || return 1
	ck "imported agent" wait_agent k7d-acc-ti 60 --project "${CLEAN}" || return 1
	ck "imported runs through k7d" k7d_booted k7d-acc-ti --project "${CLEAN}" || return 1
	ck "delete imported" incus delete -f k7d-acc-ti --project "${CLEAN}" || return 1
	detail "snapshot=k7d copy=k7d restore=k7d import=k7d"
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
server_bin="$(readlink -f "/proc/$(systemctl show -p MainPID --value incus-k7d.service)/exe")"
revision="$(cat /opt/incus-k7d/REVISION 2>/dev/null)"
case "${client_bin}:${server_bin}" in
/opt/incus-k7d/bin/incus:/opt/incus-k7d/bin/incusd) ;;
*)
	echo "FAIL preflight client=${client_bin} server=${server_bin} aren't the branch build"
	exit 1
	;;
esac
echo "INFO server=${server} client=${client_bin} server_bin=${server_bin} revision=\"${revision}\""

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

# The source instance holds a 32 MiB random data file and a custom marker.
fixture_source() {
	mkdir -p "${WORKDIR}" || return 1
	launch_k7d "${SRC}" || return 1
	wait_agent "${SRC}" 90 || return 1
	incus exec "${SRC}" -- sh -c 'head -c 33554432 /dev/urandom >/root/k7d-data; echo "custom-$(od -An -N4 -tx4 /dev/urandom | tr -d " ")" >/root/k7d-custom; sync' || return 1
	guest_digest "${SRC}" >"${WORKDIR}/digest" || return 1
	guest_cat "${SRC}" /root/k7d-custom >"${WORKDIR}/custom"
}

# The source's exported backup, taken while it's stopped.
fixture_backup() {
	incus stop "${SRC}" || return 1
	incus export "${SRC}" "${BACKUP}" --instance-only --compression none -q || return 1
	incus start "${SRC}" && wait_agent "${SRC}" 90
}

fixture "${SRC}" fixture_source
need k7d-import-retry vmm-registry-travels && fixture k7d-acc-backup fixture_backup

for c in "${CASES[@]}"; do
	run_case "${c}"
done

if [ "${FAILS}" -gt 0 ]; then
	echo "acceptance-phase2-storage: ${FAILS} of ${TOTAL} cases failed"
	exit 1
fi
echo "acceptance-phase2-storage: ${TOTAL} of ${TOTAL} cases passed"
