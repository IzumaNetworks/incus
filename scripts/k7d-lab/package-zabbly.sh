#!/bin/sh
# Package a fork client and daemon built against the matching Zabbly libraries.
set -eu
bin_dir=${1:?Supply the directory containing incusd and incus}
zabbly_version=${2:?Supply the exact incus-base package version}
output=${3:?Supply the output .deb path}
revision=$(git rev-parse --short=12 HEAD)
commit_time=$(git show -s --format=%ct HEAD)
arch=$(dpkg --print-architecture)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir -p "$stage/DEBIAN" "$stage/opt/incus/bin"
for exe in incus incusd; do
    install -m 0755 "$bin_dir/$exe" "$stage/opt/incus/bin/$exe"
    strip --strip-debug "$stage/opt/incus/bin/$exe"
done
cat > "$stage/DEBIAN/control" <<EOF
Package: incus-k7d
Version: ${zabbly_version}+k7d.${commit_time}.${revision}
Architecture: $arch
Depends: incus (= $zabbly_version), incus-client (= $zabbly_version), acl
Maintainer: Izuma Networks <support@izumanetworks.com>
Description: Incus daemon and client with the k7d VM driver
EOF
cat > "$stage/DEBIAN/preinst" <<'EOF'
#!/bin/sh
set -eu
for exe in incusd incus; do
    dpkg-divert --package incus-k7d --add --rename --divert "/opt/incus/bin/$exe.zabbly" "/opt/incus/bin/$exe"
done
EOF
cat > "$stage/DEBIAN/postrm" <<'EOF'
#!/bin/sh
set -eu
case "$1" in
    remove|abort-install|disappear)
        for exe in incusd incus; do
            path=/opt/incus/bin/$exe
            if [ "$(dpkg-divert --listpackage "$path")" = incus-k7d ]; then
                dpkg-divert --package incus-k7d --remove --rename --divert "$path.zabbly" "$path"
            fi
        done
        ;;
esac
EOF
chmod 0755 "$stage/DEBIAN/preinst" "$stage/DEBIAN/postrm"
dpkg-deb --root-owner-group -Zgzip -z3 --build "$stage" "$output"
