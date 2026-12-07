#!/bin/sh
# Builds Incus from a source tree inside a lab VM and runs it as the VM's
# Incus daemon. Run as root inside the lab VM.
#
# Usage: install-incus.sh [src-dir]   (default /root/incus-src)
#
# - Installs the build prerequisites from doc/installing.md, Go from go.mod,
#   and raft/cowsql through `make deps`, then runs `make build`.
# - Copies incusd, incus, incus-agent and the raft/cowsql libraries to
#   /opt/incus-k7d/{bin,lib}.
# - Disables the packaged incus.socket, incus.service, incus-startup.service
#   and incus-user units (the package stays installed), and starts
#   incus-k7d.service on the same /var/lib/incus. /usr/local/bin/incus points
#   at the built client.
#
# The daemon upgrades the database schema on first start, so the packaged
# daemon cannot reuse /var/lib/incus afterwards.
set -eu

SRC="${1:-/root/incus-src}"
OPT=/opt/incus-k7d
export HOME="${HOME:-/root}"
TOTAL=6

progress() {
	printf '##ITERATE-PROGRESS## {"done":%s,"total":%s,"message":"%s"}\n' "$1" "${TOTAL}" "$2"
}

cd "${SRC}"
GOVER="$(awk '/^go /{print $2}' go.mod)"

progress 0 "build prerequisites"
export DEBIAN_FRONTEND=noninteractive
if ! dpkg -s lxc-dev libuv1-dev autoconf >/dev/null 2>&1; then
	apt-get update -q
	apt-get install -yq acl attr autoconf automake dnsmasq-base git libacl1-dev libcap-dev liblxc1 lxc-dev libsqlite3-dev libtool libudev-dev liblz4-dev libuv1-dev make pkg-config rsync squashfs-tools tar tcl xz-utils ebtables gcc curl jq bc
fi

progress 1 "go ${GOVER}"
if ! /usr/local/go/bin/go version 2>/dev/null | grep -q "go${GOVER} "; then
	rm -rf /usr/local/go
	curl -fsSL "https://go.dev/dl/go${GOVER}.linux-amd64.tar.gz" | tar -C /usr/local -xz
fi

D="$(/usr/local/go/bin/go env GOPATH)/deps"
GOPATH_DIR="$(/usr/local/go/bin/go env GOPATH)"
export PATH="/usr/local/go/bin:${GOPATH_DIR}/bin:${PATH}" GOTOOLCHAIN=local
export CGO_CFLAGS="-I${D}/raft/include/ -I${D}/cowsql/include/"
export CGO_LDFLAGS="-L${D}/raft/.libs -L${D}/cowsql/.libs/"
export LD_LIBRARY_PATH="${D}/raft/.libs/:${D}/cowsql/.libs/"
export CGO_LDFLAGS_ALLOW="(-Wl,-wrap,pthread_create)|(-Wl,-z,now)"

progress 2 "make deps"
if [ ! -e "${D}/cowsql/.libs/libcowsql.so" ]; then
	make deps
fi

progress 3 "make build"
make build

progress 4 "install to ${OPT}"
GOBIN="$(go env GOPATH)/bin"
mkdir -p "${OPT}/bin" "${OPT}/lib"
for b in incusd incus incus-agent; do
	install -m 0755 "${GOBIN}/${b}" "${OPT}/bin/${b}.new"
	mv -f "${OPT}/bin/${b}.new" "${OPT}/bin/${b}"
done
cp -a "${D}"/raft/.libs/libraft.so* "${D}"/cowsql/.libs/libcowsql.so* "${OPT}/lib/"
git -C "${SRC}" rev-parse HEAD 2>/dev/null >"${OPT}/REVISION" || cat "${SRC}/.k7d-revision" >"${OPT}/REVISION" 2>/dev/null || true

progress 5 "switch daemon"
echo "# replacing: $(dpkg-query -W -f='${Package} ${Version}\n' 'incus*' 2>/dev/null | tr '\n' ';')"
echo "# active units before: $(systemctl list-units --no-legend 'incus*' 2>/dev/null | awk '{print $1"="$4}' | tr '\n' ' ')"
for u in incus-user.socket incus-user.service incus-startup.service incus.socket incus.service; do
	systemctl disable --now "${u}" >/dev/null 2>&1 || true
done
systemctl stop incus-k7d.service >/dev/null 2>&1 || true

cat >/etc/systemd/system/incus-k7d.service <<EOF
[Unit]
Description=Incus daemon (k7d lab build from source)
After=network-online.target lxcfs.service
Wants=network-online.target

[Service]
Environment=PATH=${OPT}/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
Environment=LD_LIBRARY_PATH=${OPT}/lib
ExecStart=${OPT}/bin/incusd --group incus-admin --logfile=/var/log/incus/incusd.log
ExecStartPost=${OPT}/bin/incusd waitready --timeout=600
ExecStop=${OPT}/bin/incusd shutdown
KillMode=process
TimeoutStartSec=600
TimeoutStopSec=600
Restart=on-failure
LimitNOFILE=1048576
LimitNPROC=infinity
TasksMax=infinity
Delegate=yes

[Install]
WantedBy=multi-user.target
EOF
getent group incus-admin >/dev/null || groupadd --system incus-admin
mkdir -p /var/log/incus
ln -sf "${OPT}/bin/incus" /usr/local/bin/incus
systemctl daemon-reload
systemctl enable --now incus-k7d.service

progress 6 "installed"
echo "# revision $(cat "${OPT}/REVISION" 2>/dev/null)"
/usr/local/bin/incus version
/usr/local/bin/incus query /1.0 | jq -r '.environment | "server \(.server_name) \(.server_version) driver=\(.driver) driver_version=\(.driver_version)"'
