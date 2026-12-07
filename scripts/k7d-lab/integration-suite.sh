#!/bin/sh
# Runs one test/main.sh suite (for example `basic_usage`) inside the lab VM.
#
# Usage: K7D_LAB_EXEC='<command prefix>' scripts/k7d-lab/integration-suite.sh <suite>
#
# K7D_LAB_EXEC is the prefix that runs a command as root in a lab VM that
# holds a built source tree at K7D_LAB_SRC (default /root/incus-src), for
# example `ssh cypressLinux incus exec k7d-lab-a --`. test/main.sh starts its
# own throwaway daemons. Without K7D_LAB_EXEC the suite exits 77 (skip):
# these suites need Linux, root and a built incusd.
set -eu

SUITE="${1:?usage: $0 <suite>}"
if [ -z "${K7D_LAB_EXEC:-}" ]; then
	echo "skip: K7D_LAB_EXEC is not set; ${SUITE} needs a Linux lab VM with a built incusd" >&2
	exit 77
fi

SRC="${K7D_LAB_SRC:-/root/incus-src}"
# shellcheck disable=SC2086
exec ${K7D_LAB_EXEC} env HOME=/root sh -c "export PATH=/root/go/bin:/usr/local/go/bin:\$PATH; cd ${SRC}/test && INCUS_TMPFS=1 ./main.sh ${SUITE}"
