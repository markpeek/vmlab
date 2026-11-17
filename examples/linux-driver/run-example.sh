#!/bin/sh
# Linux counterpart of examples/device-driver: deploy, watch and recover a
# deliberately panicking module in a disposable vmlab Linux guest.
set -eu

COMMAND=${1:-deploy}
[ $# -gt 0 ] && shift
VM=${VM:-panic-open-linux}
TEMPLATE=${TEMPLATE:-debian-13}
SYMBOLS=${SYMBOLS:-linux-debug}
KDIR=${KDIR:-}
IDENTITY=${IDENTITY:-$HOME/.ssh/vmlab}
STAGE_ROOT=${STAGE_ROOT:-/var/tmp/vmlab-imports/linux-driver}
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

usage()
{
	cat <<USAGE
usage: $0 [deploy|watch|recover|trigger]

  deploy   Build against KDIR, start the VM if needed, upload and insmod.
  watch    Wait for a panic and print the safe next action.
  trigger  Open /dev/panic_open in the guest (intentionally panics it).
  recover  Collect the crash and analyze it with the staged module.

Environment: VM, TEMPLATE, SYMBOLS, KDIR (kernel build tree registered as
SYMBOLS), IDENTITY, STAGE_ROOT (inside allowed_import_roots).
USAGE
}

field()
{
	sed -n 's/^[[:space:]]*"'"$1"'": "\{0,1\}\([^",]*\)"\{0,1\},\{0,1\}$/\1/p' | sed -n 1p
}

status() { vmlab --json vm status "$VM" 2>/dev/null; }

wait_for_ssh()
{
	for _ in $(seq 120); do
		vmlab vm ssh "$VM" -i "$IDENTITY" -- /bin/true >/dev/null 2>&1 && return 0
		sleep 1
	done
	echo "guest SSH did not become ready; inspect: vmlab vm logs $VM" >&2
	exit 1
}

deploy()
{
	[ -n "$KDIR" ] || { echo "set KDIR to the registered kernel build tree" >&2; exit 1; }
	build_id=$(date +%Y%m%d%H%M%S)
	make -C "$SCRIPT_DIR" KDIR="$KDIR" BUILD_ID="$build_id"
	sum=$(sha256sum "$SCRIPT_DIR/panic_open.ko" | cut -c1-16)
	install -d -m 2770 "$STAGE_ROOT/$sum"
	install -m 0640 "$SCRIPT_DIR/panic_open.ko" "$STAGE_ROOT/$sum/panic_open.ko"
	echo "$STAGE_ROOT/$sum/panic_open.ko" > "$SCRIPT_DIR/.deployed"
	if ! status >/dev/null; then
		vmlab --json run start "$VM" --template "$TEMPLATE" --symbols "$SYMBOLS" \
		    --kernel-args "nokaslr" >/dev/null
	fi
	wait_for_ssh
	vmlab vm push "$VM" "$SCRIPT_DIR/panic_open.ko" /tmp/panic_open.ko -i "$IDENTITY"
	vmlab vm ssh "$VM" -i "$IDENTITY" -- /sbin/insmod /tmp/panic_open.ko
	echo "Deployed build $build_id to $VM. Run tests, and in another terminal:"
	echo "  $0 watch"
}

watch()
{
	while :; do
		s=$(status) || { echo "VM $VM does not exist" >&2; exit 1; }
		phase=$(echo "$s" | field phase)
		state=$(echo "$s" | field guest_state)
		method=$(echo "$s" | field dump_method)
		if [ "$state" = guest-panicked ]; then
			printf '\a*** %s panicked and is paused for collection ***\n' "$VM"
			vmlab vm logs "$VM" --lines 40 | grep -i -m5 -e panic -e 'RIP:' || true
			echo "Attach a debugger now if needed, then: $0 recover"
			return 0
		fi
		if [ "$phase" = stopped ]; then
			printf '\a*** %s stopped (%s) ***\n' "$VM" "$(echo "$s" | field exit_reason)"
			[ "$method" = kdump ] && echo "The kdump vmcore is on the dump disk. Next: $0 recover"
			[ "$method" = guest-memory ] && echo "The guest stopped without pausing (no pvpanic driver?); its memory is gone. Inspect: vmlab vm logs $VM --lines 500"
			return 0
		fi
		sleep 2
	done
}

recover()
{
	module=$(cat "$SCRIPT_DIR/.deployed")
	run=$(vmlab --json run collect "$VM" | field data)
	echo "Collected $run"
	report=$(vmlab --json run analyze "$VM" --module "$module" | field data)
	echo "Analysis: $report"
	grep -m3 -e 'PANIC:' -e 'panic_open' "$report" || true
}

case "$COMMAND" in
deploy) deploy ;;
watch) watch ;;
trigger) vmlab vm ssh "$VM" -i "$IDENTITY" -- /bin/sh -c "'cat /dev/panic_open'" || true ;;
recover) recover ;;
-h|--help|help) usage ;;
*) usage >&2; exit 2 ;;
esac
