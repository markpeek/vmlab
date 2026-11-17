#!/bin/sh
# FreeBSD's external C sanitizer cannot run with ASLR and PIE together.
# Disable ASLR for this test process only, never for the host or production.
# Linux needs no wrapper; the completion check below still applies.
set -eu
output=$(mktemp "${TMPDIR:-/tmp}/vmlab-test-output.XXXXXX")
trap 'rm -f "$output"' EXIT HUP INT TERM
status=0
case "$(uname -s)" in
FreeBSD) /usr/bin/proccontrol -m aslr -s disable "$@" > "$output" 2>&1 || status=$? ;;
*) "$@" > "$output" 2>&1 || status=$? ;;
esac
cat "$output"
[ "$status" -eq 0 ] || exit "$status"
# Some C sanitizer startup failures return 0 before Go tests execute.
# Require the testing package's completion marker as an additional gate.
if ! grep -q 'PASS$' "$output"; then
 echo 'Test binary exited without the Go test completion marker.' >&2
 exit 1
fi
