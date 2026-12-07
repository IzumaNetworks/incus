#!/bin/sh
# Runs the Go unit tests of the k7d-affected packages inside a Linux build guest.
#
# Usage: scripts/k7d-lab/unit-baseline.sh <incus-remote>:<instance> [git-rev] [outdir]
#
# The guest is an Ubuntu 24.04 container with network access. The script
# installs the build prerequisites from doc/installing.md, Go from go.mod,
# and raft/cowsql through `make deps`, exports the given revision with
# `git archive`, and runs `go test -json` on the packages below. It writes
# the raw JSON stream and a per-package summary to <outdir>.
set -eu

GUEST="${1:?usage: $0 <remote>:<instance> [git-rev] [outdir]}"
REV="${2:-HEAD}"
OUTDIR="${3:-.}"
PKGS="./internal/server/instance/... ./internal/server/storage/... ./internal/server/db/..."
GOVER="$(awk '/^go /{print $2}' go.mod)"
SHA="$(git rev-parse "${REV}")"
TOTAL=5

progress() {
	printf '##ITERATE-PROGRESS## {"done":%s,"total":%s,"message":"%s"}\n' "$1" "${TOTAL}" "$2"
}

gx() {
	incus exec "${GUEST}" -- env HOME=/root sh -c "$1"
}

progress 0 "installing build prerequisites in ${GUEST}"
gx 'export DEBIAN_FRONTEND=noninteractive; command -v autoreconf >/dev/null && dpkg -s lxc-dev >/dev/null 2>&1 || { apt-get update -q && apt-get install -yq acl attr autoconf automake dnsmasq-base git libacl1-dev libcap-dev liblxc1 lxc-dev libsqlite3-dev libtool libudev-dev liblz4-dev libuv1-dev make pkg-config rsync squashfs-tools tar tcl xz-utils ebtables gcc curl jq btrfs-progs lvm2 thin-provisioning-tools; }'

progress 1 "installing go ${GOVER}"
gx "[ -x /usr/local/go/bin/go ] && /usr/local/go/bin/go version | grep -q 'go${GOVER} ' || { rm -rf /usr/local/go && curl -fsSL https://go.dev/dl/go${GOVER}.linux-amd64.tar.gz | tar -C /usr/local -xz; }"

progress 2 "exporting ${SHA} to /root/incus"
gx 'rm -rf /root/incus && mkdir -p /root/incus'
git archive --format=tar "${SHA}" | incus exec "${GUEST}" -- tar -C /root/incus -x

ENV='export PATH=/usr/local/go/bin:/root/go/bin:$PATH GOTOOLCHAIN=local; D=/root/go/deps; export CGO_CFLAGS="-I$D/raft/include/ -I$D/cowsql/include/" CGO_LDFLAGS="-L$D/raft/.libs -L$D/cowsql/.libs/" LD_LIBRARY_PATH="$D/raft/.libs/:$D/cowsql/.libs/" CGO_LDFLAGS_ALLOW="(-Wl,-wrap,pthread_create)|(-Wl,-z,now)"'

progress 3 "make deps (raft, cowsql)"
gx "${ENV}; cd /root/incus; [ -e /root/go/deps/cowsql/.libs/libcowsql.so ] || make deps >/root/make-deps.log 2>&1 || { tail -40 /root/make-deps.log; exit 1; }"

progress 4 "go test ${PKGS}"
mkdir -p "${OUTDIR}"
set +e
gx "${ENV}; cd /root/incus; go test -tags libsqlite3 -json ${PKGS}" >"${OUTDIR}/unit-baseline.json" 2>"${OUTDIR}/unit-baseline.stderr"
RC=$?
set -e

python3 - "${OUTDIR}/unit-baseline.json" "${SHA}" "${RC}" >"${OUTDIR}/unit-baseline.txt" <<'EOF'
import json, sys, collections
path, sha, rc = sys.argv[1], sys.argv[2], sys.argv[3]
c = collections.defaultdict(lambda: collections.Counter())
pkgres = {}
for line in open(path):
    try:
        e = json.loads(line)
    except ValueError:
        continue
    a, p, t = e.get("Action"), e.get("Package", ""), e.get("Test")
    if t and a in ("pass", "fail", "skip"):
        c[p][a] += 1
    elif not t and a in ("pass", "fail", "skip"):
        pkgres[p] = a
print(f"commit {sha}  go-test-exit {rc}")
print(f"{'package':70} {'result':6} {'pass':>5} {'fail':>5} {'skip':>5}")
tot = collections.Counter()
for p in sorted(set(c) | set(pkgres)):
    r = pkgres.get(p, "?")
    tot.update(c[p])
    tot[r + "_pkg"] += 1
    print(f"{p.replace('github.com/lxc/incus/v6/', ''):70} {r:6} {c[p]['pass']:5} {c[p]['fail']:5} {c[p]['skip']:5}")
print(f"TOTAL tests pass={tot['pass']} fail={tot['fail']} skip={tot['skip']}; packages pass={tot['pass_pkg']} fail={tot['fail_pkg']} skip(no tests)={tot['skip_pkg']}")
EOF
cat "${OUTDIR}/unit-baseline.txt"
progress 5 "done (go test exit ${RC})"
exit "${RC}"
