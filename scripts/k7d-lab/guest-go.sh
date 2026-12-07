#!/bin/sh
# Runs `go` for this repository inside a Linux build guest.
#
# incusd builds only on Linux (cgo, liblxc, cowsql). Testmaster's go runner
# points here, so `go test` and `go test -list` run in the guest named by
# K7D_BUILD_GUEST (default dcevant:k7d-build) against a copy of the current
# working tree. The guest must have the prerequisites that
# scripts/k7d-lab/unit-baseline.sh installs.
#
# The copy holds every tracked file plus untracked, non-ignored files outside
# .claude/. It is refreshed only when that content changes.
set -eu

GUEST="${K7D_BUILD_GUEST:-dcevant:k7d-build}"
ROOT="$(git rev-parse --show-toplevel)"
REL="$(cd "$(pwd -P)" && pwd -P)"
REL="${REL#"$(cd "${ROOT}" && pwd -P)"}"
# The copy sits at the same absolute path as the host checkout, so the paths
# that `go list` and test output report match the host tree.
REMOTE_ROOT="${ROOT}"

cd "${ROOT}"
# Concurrent invocations share one copy; a lock directory serializes the refresh.
LOCK="$(git rev-parse --git-common-dir)/k7d-guest-go.lock"
until mkdir "${LOCK}" 2>/dev/null; do sleep 0.2; done
FILES="$(mktemp)"
trap 'rm -f "${FILES}"; rmdir "${LOCK}" 2>/dev/null || true' EXIT
git ls-files -z -co --exclude-standard | tr '\0' '\n' | grep -v '^\.claude/' | while IFS= read -r f; do [ -f "$f" ] && printf '%s\n' "$f"; done >"${FILES}"
STAMP="$(tr '\n' '\0' <"${FILES}" | xargs -0 shasum | shasum | cut -d' ' -f1)"

if [ "$(incus exec "${GUEST}" -- cat "${REMOTE_ROOT}/.k7d-stamp" 2>/dev/null || true)" != "${STAMP}" ]; then
	incus exec "${GUEST}" -- sh -c "rm -rf ${REMOTE_ROOT} && mkdir -p ${REMOTE_ROOT}"
	tr '\n' '\0' <"${FILES}" | COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata --null -T - -cf - | incus exec "${GUEST}" -- tar --warning=no-unknown-keyword -C "${REMOTE_ROOT}" -xf -
	printf '%s' "${STAMP}" | incus exec "${GUEST}" -- sh -c "cat >${REMOTE_ROOT}/.k7d-stamp"
fi
rm -f "${FILES}"
rmdir "${LOCK}"
trap - EXIT

ARGS=""
for a in "$@"; do
	ARGS="${ARGS} '$(printf '%s' "$a" | sed "s/'/'\\\\''/g")'"
done

exec incus exec "${GUEST}" -- env HOME=/root sh -c '
D=/root/go/deps
export PATH=/usr/local/go/bin:/root/go/bin:$PATH GOTOOLCHAIN=local GOFLAGS=-tags=libsqlite3
export CGO_CFLAGS="-I$D/raft/include/ -I$D/cowsql/include/" CGO_LDFLAGS="-L$D/raft/.libs -L$D/cowsql/.libs/"
export LD_LIBRARY_PATH="$D/raft/.libs/:$D/cowsql/.libs/" CGO_LDFLAGS_ALLOW="(-Wl,-wrap,pthread_create)|(-Wl,-z,now)"
cd '"${REMOTE_ROOT}${REL}"' && exec go '"${ARGS}"
