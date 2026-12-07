#!/usr/bin/env bash
set -euo pipefail

# ============================================================================
# makehelp.sh — logic behind scripts/k7d-lab/Makefile
# ============================================================================
# Runs from the repository root. Lab VM A is reached as
# `ssh $K7D_LAB_HOST incus exec $K7D_LAB_VM -- ...`.
# ============================================================================

LAB_HOST="${K7D_LAB_HOST:-cypressLinux}"
LAB_VM="${K7D_LAB_VM:-k7d-lab-a}"
LAB_SERVER="${K7D_EXPECT_SERVER:-${LAB_VM}}"
BUILD_GUEST="${K7D_BUILD_GUEST:-dcevant:k7d-build}"
SRC=/root/incus-src

# ---------------------------------------------------------------------------
# Helper functions
# ---------------------------------------------------------------------------

# lab <command string>: run a shell command string as root in A. stdin is forwarded.
lab() {
    ssh -o LogLevel=ERROR "${LAB_HOST}" "incus exec ${LAB_VM} -- bash -c $(printf %q "$1")"
}

# tree_files: the files a build needs (tracked plus untracked, non-ignored, outside .claude/).
tree_files() {
    git ls-files -z -co --exclude-standard | tr '\0' '\n' | grep -v '^\.claude/' | while IFS= read -r f; do
        [ -f "$f" ] && printf '%s\n' "$f"
    done
}

# revision: HEAD plus a digest of the working tree, so uncommitted builds are identifiable.
revision() {
    local stamp
    stamp="$(tree_files | tr '\n' '\0' | xargs -0 shasum | shasum | cut -c1-12)"
    printf 'k7d %s wt:%s\n' "$(git rev-parse HEAD)" "${stamp}"
}

# ---------------------------------------------------------------------------
# Command functions
# ---------------------------------------------------------------------------

cmd_prereqs() {
    command -v incus >/dev/null || { echo "Error: incus client missing (brew install incus)" >&2; exit 1; }
    incus info "${BUILD_GUEST}" >/dev/null 2>&1 || { echo "Error: build guest ${BUILD_GUEST} not found" >&2; exit 1; }
    echo "build guest ${BUILD_GUEST}: $(incus list "${BUILD_GUEST%%:*}:" "^${BUILD_GUEST#*:}$" -f csv -c s)"
    lab 'echo "lab $(hostname): k7d $(systemctl is-active k7d.service), incus-k7d $(systemctl is-active incus-k7d.service)"' </dev/null \
        || { echo "Error: cannot reach ${LAB_VM} on ${LAB_HOST} (ssh ${LAB_HOST} incus list ${LAB_VM})" >&2; exit 1; }
}

cmd_deploy() {
    local rev
    rev="$(revision)"
    echo "==> syncing working tree (${rev}) to ${LAB_VM}:${SRC}"
    tree_files | tr '\n' '\0' | COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata --null -T - -czf - \
        | lab "rm -rf ${SRC}.new && mkdir -p ${SRC}.new && tar --warning=no-unknown-keyword -C ${SRC}.new -xzf - && rm -rf ${SRC} && mv ${SRC}.new ${SRC} && echo '${rev}' >${SRC}/.k7d-revision"
    echo "==> building and installing in ${LAB_VM}"
    lab "sh ${SRC}/scripts/k7d-lab/install-incus.sh ${SRC}" </dev/null
    echo "==> verifying identity"
    lab "cat /opt/incus-k7d/REVISION; incus query /1.0 | jq -r '.environment.server_name'" </dev/null >/tmp/k7d-deploy-id.$$
    local got_rev got_name
    got_rev="$(sed -n 1p /tmp/k7d-deploy-id.$$)"
    got_name="$(sed -n 2p /tmp/k7d-deploy-id.$$)"
    rm -f /tmp/k7d-deploy-id.$$
    if [ "${got_rev}" != "${rev}" ] || [ "${got_name}" != "${LAB_SERVER}" ]; then
        echo "Error: identity mismatch: revision '${got_rev}' (want '${rev}'), server_name '${got_name}' (want '${LAB_SERVER}')" >&2
        exit 1
    fi
    echo "deployed ${rev} to server ${got_name}"
}

cmd_lab_script() {
    local script="$1"
    shift
    lab "mkdir -p /root/k7d-lab && cat >/root/k7d-lab/${script} && chmod +x /root/k7d-lab/${script}" <"scripts/k7d-lab/${script}"
    lab "cd /root/k7d-lab && K7D_EXPECT_SERVER=${LAB_SERVER} ./${script} $*" </dev/null
}

cmd_fmt() {
    git diff --name-only --diff-filter=AM HEAD -- '*.go' | xargs -r gofmt -w
    git ls-files -o --exclude-standard -- '*.go' | xargs -r gofmt -w
}

cmd_run() {
    if [ "$#" -gt 0 ]; then
        lab "incus $*" </dev/null
        return
    fi
    lab "cat /opt/incus-k7d/REVISION; incus query /1.0 | jq -r '.environment | \"server \(.server_name) driver=\(.driver) driver_version=\(.driver_version)\"'; incus list" </dev/null
}

cmd_uninstall() {
    cat <<EOT
The lab install replaces the packaged Incus in ${LAB_VM}. To roll back by hand:
  ssh ${LAB_HOST} incus exec ${LAB_VM} -- systemctl disable --now incus-k7d.service
  ssh ${LAB_HOST} incus exec ${LAB_VM} -- rm /usr/local/bin/incus
The database is upgraded to the 6.17 schema; restore A's 'clean' snapshot for a full rollback.
EOT
}

cmd_clean() {
    incus exec "${BUILD_GUEST}" -- rm -rf "$(git rev-parse --show-toplevel)"
}

# ---------------------------------------------------------------------------
# Dispatcher — one entry per makehelp.sh-delegated target
# ---------------------------------------------------------------------------

case "${1:-}" in
    prereqs)    cmd_prereqs ;;
    deploy)     cmd_deploy ;;
    lab-script) shift; cmd_lab_script "$@" ;;
    fmt)        cmd_fmt ;;
    run)        shift; cmd_run "$@" ;;
    uninstall)  cmd_uninstall ;;
    clean)      cmd_clean ;;
    *)
        echo "Usage: $0 {prereqs|deploy|lab-script|fmt|run|uninstall|clean}" >&2
        exit 1
        ;;
esac
