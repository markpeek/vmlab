#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
[ "${BHYVE_LAB_ENABLE:-}" = 1 ] || { echo 'Set BHYVE_LAB_ENABLE=1 after preparing the dedicated host described in docs/testing.md.' >&2; exit 1; }
[ "$(id -u)" = 0 ] || { echo 'Native acceptance requires root to start the test daemon.' >&2; exit 1; }
case "${BHYVE_LAB_TEST_STORAGE_BACKEND:-zfs}" in
 zfs) : "${BHYVE_LAB_TEST_ZFS_ROOT:?Set a dedicated dataset ending in /bhyve-lab-go-test}" ;;
 file) : "${BHYVE_LAB_TEST_STORAGE_ROOT:?Set a new absolute directory ending in /bhyve-lab-go-test}" ;;
 *) echo 'Storage backend must be zfs or file' >&2; exit 1 ;;
esac
: "${BHYVE_LAB_TEST_IMAGE:?Set the approved GPT/UFS raw image}"
: "${BHYVE_LAB_TEST_SYMBOLS:?Set the matching kernel and symbol directory}"
: "${BHYVE_LAB_TEST_IDENTITY:?Set the client SSH private-key path}"
: "${BHYVE_LAB_TEST_PUBLIC_KEY:?Set its public-key path}"
exec go test -tags=lab ./tests -run '^TestNativeLab$' -count=1 -v -timeout 20m
