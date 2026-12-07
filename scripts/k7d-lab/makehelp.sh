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

cmd_register_phase3_tests() {
    local suite file id
    for suite in group kubernetes cross-host; do
        file="scripts/k7d-lab/acceptance-phase3-${suite}.py"
        while read -r id; do
            if testmaster test show "${id}" >/dev/null 2>&1; then
                continue
            fi
            testmaster test add "${id}" --kind shell --serial --file "${file}" \
                --cmd "make -C scripts/k7d-lab test-acceptance-phase3-${suite} CASES=${id#k7d-lab.}"
        done < <(sed -n 's/^# TESTMASTER: id=\([^ ]*\) .*$/\1/p' "${file}")
    done
}

# A single-member suite in a clustered lab runs with the other members evacuated, so untargeted
# placement lands on the lab VM it checks; the members are restored afterwards.
# acceptance-cluster.sh runs on the whole cluster.
cmd_lab_script() {
    local script="$1" pin=""
    shift
    lab "mkdir -p /root/k7d-lab && cat >/root/k7d-lab/${script} && chmod +x /root/k7d-lab/${script}" <"scripts/k7d-lab/${script}"
    if [[ "${script}" != acceptance-cluster.sh && "${script}" != acceptance-phase3-* ]]; then
        pin='others=""
if [ "$(incus query /1.0 | jq -r .environment.server_clustered)" = true ]; then
    others="$(incus cluster list -f csv -c ns | awk -F, -v me="$(hostname)" '"'"'$1 != me && $2 == "ONLINE" {print $1}'"'"')"
fi
restore() { for m in ${others}; do incus cluster restore "${m}" --force >/dev/null || echo "WARN cluster member ${m} not restored"; done; }
trap restore EXIT
for m in ${others}; do
    for _ in $(seq 1 60); do incus cluster evacuate "${m}" --force >/dev/null 2>&1 && break; sleep 1; done
    echo "INFO cluster member ${m} evacuated for this suite"
done
'
    fi
    lab "${pin}cd /root/k7d-lab && K7D_EXPECT_SERVER=${LAB_SERVER} ./${script} $*" </dev/null
}

# labvm <vm> <command string>: run a shell command string as root in the named lab VM.
labvm() {
    ssh -o LogLevel=ERROR "${LAB_HOST}" "incus exec $1 -- bash -c $(printf %q "$2")"
}

# Configure the authenticated A-to-B command path used by cluster acceptance cases.
cmd_cluster_test_access() {
    local a="${K7D_LAB_VM_A:-k7d-lab-a}" b="${K7D_LAB_VM_B:-k7d-lab-b}"
    local b_ip="${K7D_LAB_B_IP:-10.77.70.154}" key
    echo "==> root ssh from ${a} to ${b} (cluster tests reach B through it)"
    labvm "${b}" "command -v sshd >/dev/null || DEBIAN_FRONTEND=noninteractive apt-get install -yq openssh-server >/dev/null; systemctl enable --now ssh >/dev/null 2>&1; echo sshd \$(systemctl is-active ssh)" </dev/null
    key="$(labvm "${a}" "test -f /root/.ssh/id_ed25519 || ssh-keygen -q -t ed25519 -N '' -f /root/.ssh/id_ed25519; cat /root/.ssh/id_ed25519.pub" </dev/null)"
    printf '%s\n' "${key}" | labvm "${b}" "mkdir -p -m 0700 /root/.ssh && touch /root/.ssh/authorized_keys && k=\$(cat) && (grep -qxF \"\$k\" /root/.ssh/authorized_keys || echo \"\$k\" >>/root/.ssh/authorized_keys)"
    labvm "${a}" "ssh -n -o BatchMode=yes -o StrictHostKeyChecking=accept-new root@${b_ip} hostname" </dev/null
}

# cmd_cluster forms the inner Incus cluster from lab VMs A (bootstrap member, keeps its data)
# and B (joins; its local Incus state is wiped). Both must run the branch build. Steps that are
# already done are skipped.
cmd_cluster() {
    local a="${K7D_LAB_VM_A:-k7d-lab-a}" b="${K7D_LAB_VM_B:-k7d-lab-b}"
    local a_ip="${K7D_LAB_A_IP:-10.77.70.149}" b_ip="${K7D_LAB_B_IP:-10.77.70.154}"
    local token

    echo "==> k7d host path drop-in on ${b}"
    labvm "${b}" "mkdir -p /etc/systemd/system/k7d.service.d && cat >/etc/systemd/system/k7d.service.d/incus.conf && systemctl daemon-reload && systemctl restart k7d.service && echo k7d \$(systemctl is-active k7d.service)" <scripts/k7d-lab/k7d-incus.conf

    cmd_cluster_test_access

    echo "==> bootstrap member ${a}"
    labvm "${a}" "[ \$(hostname) = ${a} ] || exit 1; if [ \"\$(incus query /1.0 | jq -r .environment.server_clustered)\" != true ]; then incus config set core.https_address ${a_ip}:8443 && incus cluster enable ${a}; fi; incus cluster list -f csv -c nus" </dev/null

    if labvm "${a}" "incus cluster list -f csv -c n | grep -qx ${b}" </dev/null; then
        echo "==> ${b} is already a member"
    else
        echo "==> joining ${b} (its local Incus state is wiped)"
        token="$(labvm "${a}" "incus cluster add ${b} --quiet" </dev/null)"
        labvm "${b}" "[ \$(hostname) = ${b} ] || exit 1; systemctl stop incus-k7d.service; rm -rf /var/lib/incus /var/lib/k7d-lab/incus/*; systemctl start incus-k7d.service && incus admin waitready --timeout=120" </dev/null
        printf 'cluster:\n  enabled: true\n  server_name: %s\n  server_address: %s:8443\n  cluster_token: %s\n  member_config:\n  - entity: storage-pool\n    name: lab\n    key: source\n    value: /var/lib/k7d-lab/incus\n' "${b}" "${b_ip}" "${token}" |
            labvm "${b}" "incus admin init --preseed"
    fi

    echo "==> cluster"
    labvm "${a}" "incus cluster list -f csv -c nusr; for m in ${a} ${b}; do echo \"\$m drivers: \$(incus query \"/1.0?target=\$m\" | jq -r .environment.driver)\"; done" </dev/null
}

# cmd_fixtures prepares the images the acceptance suites launch from, in A's inner Incus:
# ubuntu-24.04-k7d (full root disk) and ubuntu-24.04-k7d-s (4 GiB root file system, for the
# storage and cluster suites). An image whose alias exists is kept, so a rerun creates nothing.
# Needs a deployed tree (make install-dev) and k7d's Ubuntu 24.04 node base image in A.
cmd_fixtures() {
    lab "[ \$(hostname) = ${LAB_VM} ] || { echo 'Error: not in ${LAB_VM}' >&2; exit 1; }
ls /var/lib/k7d/disks/base-images/ubuntu-24.04-*.img >/dev/null 2>&1 || { echo 'Error: no k7d base image in /var/lib/k7d/disks/base-images; build it with k7d guest/ubuntu/build-node-image.sh' >&2; exit 1; }
[ -x ${SRC}/scripts/k7d-lab/build-k7d-image.sh ] || [ -f ${SRC}/scripts/k7d-lab/build-k7d-image.sh ] || { echo 'Error: no deployed tree in ${SRC}; run make install-dev' >&2; exit 1; }
for spec in ubuntu-24.04-k7d: ubuntu-24.04-k7d-s:4G; do
    alias=\${spec%%:*}; size=\${spec#*:}
    if incus image info \"\${alias}\" >/dev/null 2>&1; then
        echo \"fixture \${alias}: present \$(incus image info \"\${alias}\" | awk '/^Fingerprint/ {print substr(\$2,1,12)}')\"
    else
        echo \"fixture \${alias}: building\"
        ALIAS=\"\${alias}\" ROOT_FS_SIZE=\"\${size}\" bash ${SRC}/scripts/k7d-lab/build-k7d-image.sh | grep -v '^##ITERATE-PROGRESS##'
    fi
done
echo \"images: \$(incus image list -f csv -c l | grep -c .) aliases: \$(incus image alias list -f csv | cut -d, -f1 | sort | paste -sd' ' -)\"" </dev/null
}

# cmd_clean_fixtures removes what the acceptance suites leave behind in A's inner Incus: every
# instance, project, profile, image and trust entry named k7d-acc-*. IMAGES=1 also deletes the
# fixture images, which make fixtures rebuilds under the same aliases.
cmd_clean_fixtures() {
    lab "[ \$(hostname) = ${LAB_VM} ] || { echo 'Error: not in ${LAB_VM}' >&2; exit 1; }
n=0
for p in \$(incus project list -f csv -c n | sed 's/ (current)//'); do
    for i in \$(incus list --project \"\$p\" -f csv -c n | grep '^k7d-acc-' || true); do incus delete -f --project \"\$p\" \"\$i\" && echo \"  instance \$p/\$i\" && n=\$((n+1)); done
done
for a in \$(incus image alias list -f csv | cut -d, -f1 | grep '^k7d-acc-' || true); do incus image delete \"\$a\" && echo \"  image \$a\" && n=\$((n+1)); done
for p in \$(incus profile list -f csv -c n | grep '^k7d-acc-' || true); do incus profile delete \"\$p\" && echo \"  profile \$p\" && n=\$((n+1)); done
for p in \$(incus project list -f csv -c n | grep '^k7d-acc-' || true); do incus project delete \"\$p\" --force 2>/dev/null || incus project delete \"\$p\"; echo \"  project \$p\"; n=\$((n+1)); done
for f in \$(incus config trust list -f csv -c nf | awk -F, '\$1 ~ /^k7d-acc-/ {print \$2}'); do incus config trust remove \"\$f\" && echo \"  trust \$f\" && n=\$((n+1)); done
if [ '${IMAGES:-}' = 1 ]; then
    for a in ubuntu-24.04-k7d ubuntu-24.04-k7d-s; do incus image info \"\$a\" >/dev/null 2>&1 && incus image delete \"\$a\" && echo \"  image \$a\" && n=\$((n+1)); done
fi
echo \"removed \${n}; left: instances \$(incus list --all-projects -f csv -c n | grep -c '^k7d-acc-' || true), k7d VMs \$(k7c '{\"op\":\"list_vms\"}' 2>/dev/null | jq -r '.vms | length' 2>/dev/null || echo ?), images \$(incus image list -f csv -c l | grep -c . || true)\"" </dev/null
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
    register-phase3-tests) cmd_register_phase3_tests ;;
    lab-script) shift; cmd_lab_script "$@" ;;
    cluster)    cmd_cluster ;;
    cluster-test-access) cmd_cluster_test_access ;;
    fixtures)   cmd_fixtures ;;
    clean-fixtures) cmd_clean_fixtures ;;
    fmt)        cmd_fmt ;;
    run)        shift; cmd_run "$@" ;;
    uninstall)  cmd_uninstall ;;
    clean)      cmd_clean ;;
    *)
        echo "Usage: $0 {prereqs|deploy|register-phase3-tests|lab-script|cluster|cluster-test-access|fixtures|clean-fixtures|fmt|run|uninstall|clean}" >&2
        exit 1
        ;;
esac
