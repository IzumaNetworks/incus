#!/bin/bash
# Packages k7d's Ubuntu 24.04 node image as an Incus VM image for the k7d
# driver and imports it into the local Incus. Run as root inside the lab VM.
#
# Usage: build-k7d-image.sh [base-image-prefix]
#
# The base image comes from k7d's guest/ubuntu/build-node-image.sh (default:
# the newest /var/lib/k7d/disks/base-images/ubuntu-24.04-*.img with its
# .vmlinuz). The Incus image is the usual split VM image:
#   metadata tarball  metadata.yaml (requirements.vm_driver=k7d),
#                     boot/vmlinuz and boot/cmdline, which the VM image
#                     unpack places in the instance's volume
#   rootfs            a GPT disk whose partition 1 holds the ext4 root file
#                     system, as qcow2, with incus-agent's
#                     systemd unit, which loads the agent from the
#                     read-only disk labelled incus-agent that the k7d
#                     driver attaches at each start
# The image is imported with alias ${ALIAS:-ubuntu-24.04-k7d}. ROOT_FS_SIZE
# (resize2fs size, such as 4G) shrinks the root file system and its disk, for
# images whose instances are copied, exported and moved in tests. Image
# preparation time is printed separately from any test timing.
set -euo pipefail

ALIAS="${ALIAS:-ubuntu-24.04-k7d}"
BASE="${1:-$(ls -t /var/lib/k7d/disks/base-images/ubuntu-24.04-*.img | head -1)}"
BASE="${BASE%.img}"
SRC="${INCUS_SRC:-/root/incus-src}"
WORK="$(mktemp -d /var/lib/k7d-lab/k7d-image.XXXXXX)"
MNT="${WORK}/mnt"
T0="$(date +%s)"

cleanup() {
	umount "${MNT}" 2>/dev/null || true
	rm -rf "${WORK}"
}
trap cleanup EXIT

progress() {
	printf '##ITERATE-PROGRESS## {"done":%s,"total":5,"message":"%s"}\n' "$1" "$2"
}

[ -f "${BASE}.img" ] && [ -f "${BASE}.vmlinuz" ] || { echo "missing ${BASE}.img or .vmlinuz" >&2; exit 1; }

progress 0 "copy base disk"
cp --sparse=always "${BASE}.img" "${WORK}/root.img"

progress 1 "install incus-agent unit"
mkdir -p "${MNT}"
mount -o loop "${WORK}/root.img" "${MNT}"
install -D -m 0755 "${SRC}/internal/server/instance/drivers/agent-loader/incus-agent-setup" "${MNT}/usr/lib/incus-agent/incus-agent-setup"
cat >"${MNT}/etc/systemd/system/incus-agent.service" <<'EOF'
[Unit]
Description=Incus - agent (k7d config disk)
Documentation=https://linuxcontainers.org/incus/docs/main/
Wants=dev-disk-by\x2dlabel-incus\x2dagent.device
After=systemd-modules-load.service local-fs.target dev-disk-by\x2dlabel-incus\x2dagent.device
Before=multi-user.target

[Service]
Type=notify
WorkingDirectory=-/run/incus_agent
ExecStartPre=-/sbin/modprobe vmw_vsock_virtio_transport
ExecStartPre=/usr/lib/incus-agent/incus-agent-setup
ExecStart=/run/incus_agent/incus-agent
Restart=on-failure
RestartSec=2s
StartLimitInterval=60
StartLimitBurst=10

[Install]
WantedBy=multi-user.target
EOF
ln -sf /etc/systemd/system/incus-agent.service "${MNT}/etc/systemd/system/multi-user.target.wants/incus-agent.service"
. "${MNT}/etc/os-release"
umount "${MNT}"

if [ -n "${ROOT_FS_SIZE:-}" ]; then
	e2fsck -fy "${WORK}/root.img" >/dev/null
	resize2fs "${WORK}/root.img" "${ROOT_FS_SIZE}"
	truncate -s "$(($(dumpe2fs -h "${WORK}/root.img" 2>/dev/null | awk -F: '/^Block count/ {print $2}') * 4096))" "${WORK}/root.img"
fi

progress 2 "partition and convert root disk to qcow2"
# Incus treats a VM root volume as a partitioned disk (it rewrites the GPT
# backup header after unpacking), so the ext4 file system goes into
# partition 1 of a GPT disk and the guest boots root=/dev/vda1.
SIZE="$(stat -c %s "${WORK}/root.img")"
truncate -s "$((SIZE + 2 * 1024 * 1024))" "${WORK}/disk.img"
printf 'label: gpt\nstart=2048, type=0FC63DAF-8483-4772-8E79-3D69D8477DE4, name=k7d-root\n' | sfdisk -q "${WORK}/disk.img"
dd if="${WORK}/root.img" of="${WORK}/disk.img" bs=1M seek=1 conv=notrunc,sparse status=none
rm -f "${WORK}/root.img"
qemu-img convert -c -f raw -O qcow2 "${WORK}/disk.img" "${WORK}/rootfs.qcow2"

progress 3 "metadata tarball"
mkdir -p "${WORK}/meta/boot" "${WORK}/meta/templates"
install -m 0644 "${BASE}.vmlinuz" "${WORK}/meta/boot/vmlinuz"
printf '%s\n' "console=ttyS0 earlyprintk=serial,ttyS0,115200 noapic reboot=k panic=1 pci=off net.ifnames=0 root=/dev/vda1 rootfstype=ext4 rw mitigations=off clocksource=kvm-clock lsm=landlock,lockdown,yama,integrity,apparmor,bpf" >"${WORK}/meta/boot/cmdline"
cat >"${WORK}/meta/metadata.yaml" <<EOF
architecture: x86_64
creation_date: $(date +%s)
properties:
  architecture: amd64
  description: Ubuntu ${VERSION_ID} amd64 (k7d node image $(basename "${BASE}"))
  os: Ubuntu
  release: ${VERSION_CODENAME}
  variant: k7d
  requirements.vm_driver: k7d
templates: {}
EOF
tar -C "${WORK}/meta" -cJf "${WORK}/meta.tar.xz" metadata.yaml boot templates

progress 4 "import into Incus"
incus image delete "${ALIAS}" 2>/dev/null || true
incus image import "${WORK}/meta.tar.xz" "${WORK}/rootfs.qcow2" --alias "${ALIAS}"
progress 5 "done"
incus image info "${ALIAS}" | sed -n '1,12p'
echo "# image preparation took $(( $(date +%s) - T0 ))s (not part of test timings)"
