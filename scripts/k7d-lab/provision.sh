#!/usr/bin/env bash
# Provision one k7d lab VM (k7d-lab-a or k7d-lab-b). Runs as root inside the
# guest. Phases run in order; each is idempotent.
#
#   provision.sh base    apt packages, reflink XFS data disk, rustup toolchain
#   provision.sh k7d     build k7d from /root/k7d.bundle (pinned commit) with
#                        `make release`, install with the release install.sh
#   provision.sh incus   inner Incus (Ubuntu noble package) on the data disk
#   provision.sh all     the three phases above
#
# Layout:
#   /dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_incus_data  XFS reflink=1, LABEL=k7dlab
#   /var/lib/k7d-lab            data disk mount
#   /var/lib/k7d-lab/k7d        bind-mounted at /var/lib/k7d (k7d state, disks.img)
#   /var/lib/k7d-lab/incus      inner Incus `dir` storage pool `lab`
#   /var/lib/k7d-lab/src/k7d    k7d checkout and build tree
set -euo pipefail

K7D_COMMIT="${K7D_COMMIT:-d85d3ede0dbd3873c668ab84f90828ab91443e6b}"
DATA_DEV=/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_incus_data
LAB=/var/lib/k7d-lab
SRC="$LAB/src/k7d"
export DEBIAN_FRONTEND=noninteractive

phase_base() {
    apt-get update -q
    apt-get install -yq --no-install-recommends \
        build-essential pkg-config libssl-dev flex bison libelf-dev bc cpio \
        xz-utils zstd curl ca-certificates git jq python3 xfsprogs \
        busybox-static musl-tools docker.io virtiofsd iptables nftables \
        iproute2 kmod rsync clang dwarves
    systemctl enable --now docker

    if ! blkid -L k7dlab >/dev/null 2>&1; then
        mkfs.xfs -f -m reflink=1 -L k7dlab "$DATA_DEV"
    fi
    mkdir -p "$LAB" /var/lib/k7d
    grep -q 'LABEL=k7dlab' /etc/fstab ||
        echo "LABEL=k7dlab $LAB xfs defaults,nofail 0 2" >>/etc/fstab
    mountpoint -q "$LAB" || mount "$LAB"
    mkdir -p "$LAB/k7d" "$LAB/incus" "$LAB/src"
    grep -q " /var/lib/k7d none bind" /etc/fstab ||
        echo "$LAB/k7d /var/lib/k7d none bind,nofail,x-systemd.requires-mounts-for=$LAB 0 0" >>/etc/fstab
    mountpoint -q /var/lib/k7d || mount /var/lib/k7d

    if [[ ! -x /root/.cargo/bin/rustup ]]; then
        curl -fsSL https://sh.rustup.rs | sh -s -- -y --profile minimal --default-toolchain none
    fi
}

phase_k7d() {
    # shellcheck disable=SC1091
    source /root/.cargo/env
    if [[ ! -d "$SRC/.git" ]]; then
        git clone /root/k7d.bundle "$SRC"
    fi
    git -C "$SRC" -c advice.detachedHead=false checkout "$K7D_COMMIT"
    [[ "$(git -C "$SRC" rev-parse HEAD)" == "$K7D_COMMIT" ]]
    cd "$SRC"
    rustup show active-toolchain || rustup toolchain install
    make release
    local ver tgz
    ver="$(sed -n 's/^version = "\(.*\)"/\1/p' Cargo.toml | head -1)"
    tgz="dist/k7d-v${ver}-x86_64-linux"
    (cd "$tgz" && ./install.sh)
    install -d /usr/local/share/k7d
    echo "$K7D_COMMIT" >/usr/local/share/k7d/COMMIT
}

phase_incus() {
    apt-get install -yq incus qemu-system-x86 ovmf
    if ! incus storage show lab >/dev/null 2>&1; then
        cat <<EOF | incus admin init --preseed
config:
  core.https_address: '[::]:8443'
storage_pools:
- name: lab
  driver: dir
  config:
    source: $LAB/incus
networks:
- name: incusbr0
  type: bridge
  config:
    ipv4.address: 10.88.0.1/24
    ipv4.nat: "true"
    ipv6.address: none
profiles:
- name: default
  devices:
    root:
      path: /
      pool: lab
      type: disk
    eth0:
      name: eth0
      network: incusbr0
      type: nic
EOF
    fi
}

case "${1:-all}" in
base) phase_base ;;
k7d) phase_k7d ;;
incus) phase_incus ;;
all) phase_base; phase_k7d; phase_incus ;;
*) echo "usage: $0 base|k7d|incus|all" >&2; exit 2 ;;
esac
