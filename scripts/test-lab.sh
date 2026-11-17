#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
[ "${VMLAB_ENABLE:-}" = 1 ] || { echo 'Set VMLAB_ENABLE=1 after preparing the dedicated host described in docs/testing.md.' >&2; exit 1; }
[ "$(id -u)" = 0 ] || { echo 'Native acceptance requires root to start the test daemon.' >&2; exit 1; }
case "${VMLAB_TEST_STORAGE_BACKEND:-zfs}" in
 zfs) : "${VMLAB_TEST_ZFS_ROOT:?Set a dedicated dataset ending in /vmlab-test}" ;;
 file) : "${VMLAB_TEST_STORAGE_ROOT:?Set a new absolute directory ending in /vmlab-test}" ;;
 *) echo 'Storage backend must be zfs or file' >&2; exit 1 ;;
esac
case "${VMLAB_TEST_GUEST_OS:-freebsd}" in
 freebsd) ;;
 linux) : "${VMLAB_TEST_ROOT_DEVICE:?Set the Linux template root= device, such as /dev/vda1}" ;;
 *) echo 'Guest OS must be freebsd or linux' >&2; exit 1 ;;
esac
: "${VMLAB_TEST_IMAGE:?Set the approved raw image (GPT/UFS FreeBSD or cloud-init Linux)}"
: "${VMLAB_TEST_SYMBOLS:?Set the matching kernel and symbol directory (VMLAB_TEST_SYMBOLS_KIND=bundle for a bundle)}"
: "${VMLAB_TEST_IDENTITY:?Set the client SSH private-key path}"
: "${VMLAB_TEST_PUBLIC_KEY:?Set its public-key path}"
exec go test -tags=lab ./tests -run '^TestNativeLab$' -count=1 -v -timeout 20m
