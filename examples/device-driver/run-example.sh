#!/bin/sh

set -eu

COMMAND=deploy
VM=panic-open-lab
TEMPLATE=freebsd-15-ufs
SYMBOLS=generic-15
KERNBUILDDIR=/usr/obj/usr/src/amd64.amd64/sys/GENERIC
IDENTITY=${HOME}/.ssh/bhyve-lab
STAGE_ROOT=/var/tmp/bhyve-lab-imports/device-driver
ASSUME_YES=false
ENABLE_DDB=false
GDB_PORT=
POLL_SECONDS=2
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

usage()
{
	cat <<EOF
usage: $0 [deploy|watch|recover|demo] [OPTIONS]

Commands:
  deploy   Build, upload, and load the driver, then return (default).
  watch    Wait for a panic or stop and print the safe next action.
  recover  Collect a completed dump, reboot, and run kgdb.
  demo     Deploy, intentionally open the device, and recover automatically.

Options:
  --ddb                Set debug.debugger_on_panic=1 during deploy.
  --gdb-port PORT      Configure a new VM with a loopback GDB listener.
  --yes                Skip the destructive confirmation for demo.
  --name NAME          VM name (default: panic-open-lab).
  --template NAME      Template name (default: freebsd-15-ufs).
  --symbols NAME       Symbol-set name (default: generic-15).
  --kernel-build DIR   Matching kernel build directory.
  --identity FILE      SSH private key.
  --stage-root DIR     Allowed import directory for module/debug pairs.
  --poll-seconds N     Watch interval (default: 2).
EOF
}

json_string()
{
	key=$1
	sed -n 's/^[[:space:]]*"'"${key}"'": "\([^"]*\)"[,]*$/\1/p' |
	    sed -n '1p'
}

json_number()
{
	key=$1
	sed -n 's/^[[:space:]]*"'"${key}"'": \([0-9][0-9]*\)[,]*$/\1/p' |
	    sed -n '1p'
}

fail()
{
	echo "panic-open example: $*" >&2
	echo "Evidence was retained. Inspect with:" >&2
	echo "  bhyve-lab vm logs ${VM} --lines 500" >&2
	echo "  bhyve-lab run status ${VM}" >&2
	exit 1
}

wait_for_ssh()
{
	tries=0
	while [ "${tries}" -lt 120 ]; do
		if bhyve-lab vm ssh "${VM}" -i "${IDENTITY}" -- /usr/bin/true \
		    >/dev/null 2>&1; then
			return 0
		fi
		tries=$((tries + 1))
		sleep 1
	done
	return 1
}

validate_options()
{
	case ${VM} in
	''|*[!A-Za-z0-9_-]*) fail "VM name contains unsupported characters" ;;
	esac
	case ${POLL_SECONDS} in
	''|*[!0-9]*) fail "--poll-seconds must be a positive integer" ;;
	esac
	[ "${POLL_SECONDS}" -gt 0 ] || fail "--poll-seconds must be positive"
	if [ -n "${GDB_PORT}" ]; then
		case ${GDB_PORT} in
		*[!0-9]*) fail "--gdb-port must be numeric" ;;
		esac
		[ "${GDB_PORT}" -gt 0 ] && [ "${GDB_PORT}" -le 65535 ] || \
		    fail "--gdb-port must be between 1 and 65535"
	fi
	RECEIPT=${STAGE_ROOT}/latest-${VM}.txt
}

write_receipt()
{
	umask 007
	{
		printf '%s\n' "${BUILD_ID}"
		printf '%s\n' "${STAGED_MODULE}"
		printf '%s\n' "${TEMPLATE}"
		printf '%s\n' "${SYMBOLS}"
		printf '%s\n' "${DEBUGGER_ON_PANIC}"
		printf '%s\n' "${ACTIVE_GDB_PORT}"
	} > "${RECEIPT}"
	chmod 0660 "${RECEIPT}"
}

load_receipt()
{
	[ -f "${RECEIPT}" ] || \
	    fail "no deployment receipt; run '$0 deploy --name ${VM}' first"
	BUILD_ID=$(sed -n '1p' "${RECEIPT}")
	STAGED_MODULE=$(sed -n '2p' "${RECEIPT}")
	DEPLOYED_TEMPLATE=$(sed -n '3p' "${RECEIPT}")
	DEPLOYED_SYMBOLS=$(sed -n '4p' "${RECEIPT}")
	DEBUGGER_ON_PANIC=$(sed -n '5p' "${RECEIPT}")
	ACTIVE_GDB_PORT=$(sed -n '6p' "${RECEIPT}")
	[ -n "${BUILD_ID}" ] && [ -s "${STAGED_MODULE}" ] || \
	    fail "deployment receipt is incomplete or its module is missing"
	[ "${DEPLOYED_TEMPLATE}" = "${TEMPLATE}" ] || \
	    fail "receipt uses template ${DEPLOYED_TEMPLATE}, not ${TEMPLATE}"
	[ "${DEPLOYED_SYMBOLS}" = "${SYMBOLS}" ] || \
	    fail "receipt uses symbols ${DEPLOYED_SYMBOLS}, not ${SYMBOLS}"
}

ensure_vm()
{
	if status=$(bhyve-lab --json run status "${VM}" 2>/dev/null); then
		phase=$(printf '%s\n' "${status}" | json_string phase)
		actual_template=$(printf '%s\n' "${status}" | json_string template)
		actual_symbols=$(printf '%s\n' "${status}" | json_string symbols)
		actual_gdb_port=$(printf '%s\n' "${status}" | json_number gdb_port)
		[ "${actual_template}" = "${TEMPLATE}" ] || \
		    fail "existing VM uses template ${actual_template}, not ${TEMPLATE}"
		[ "${actual_symbols}" = "${SYMBOLS}" ] || \
		    fail "existing VM uses symbols ${actual_symbols}, not ${SYMBOLS}"
		if [ -n "${GDB_PORT}" ] && [ "${actual_gdb_port}" != "${GDB_PORT}" ]; then
			fail "existing VM does not use requested GDB port ${GDB_PORT}"
		fi
		case ${phase} in
		running) ;;
		created|collected) bhyve-lab vm start "${VM}" >/dev/null ;;
		stopped) fail "VM is stopped; inspect or recover its evidence before reuse" ;;
		*) fail "VM has unexpected phase: ${phase}" ;;
		esac
		ACTIVE_GDB_PORT=${actual_gdb_port}
	else
		if [ -n "${GDB_PORT}" ]; then
			bhyve-lab vm create "${VM}" --template "${TEMPLATE}" \
			    --symbols "${SYMBOLS}" --disposable \
			    --gdb-port "${GDB_PORT}" >/dev/null || \
			    fail "could not create VM"
			bhyve-lab vm start "${VM}" >/dev/null || fail "could not start VM"
			ACTIVE_GDB_PORT=${GDB_PORT}
		else
			bhyve-lab run start "${VM}" --template "${TEMPLATE}" \
			    --symbols "${SYMBOLS}" >/dev/null || fail "could not create VM"
			ACTIVE_GDB_PORT=
		fi
	fi
}

deploy_driver()
{
	echo "Checking the bhyve lab host..."
	bhyve-lab --json host doctor >/dev/null || fail "host doctor failed"
	[ -d "${KERNBUILDDIR}" ] || \
	    fail "kernel build directory not found: ${KERNBUILDDIR}"
	[ -f "${IDENTITY}" ] || fail "SSH identity not found: ${IDENTITY}"

	BUILD_ID=$(date -u +%Y%m%d%H%M%S)-$$
	echo "Building panic_open (build ${BUILD_ID})..."
	make -C "${SCRIPT_DIR}" KERNBUILDDIR="${KERNBUILDDIR}" \
	    BUILD_ID="${BUILD_ID}" clean >/dev/null
	make -C "${SCRIPT_DIR}" KERNBUILDDIR="${KERNBUILDDIR}" \
	    BUILD_ID="${BUILD_ID}"
	[ -s "${SCRIPT_DIR}/panic_open.ko" ] || fail "panic_open.ko was not built"
	[ -s "${SCRIPT_DIR}/panic_open.ko.debug" ] || \
	    fail "panic_open.ko.debug was not built"

	MODULE_SHA=$(sha256 -q "${SCRIPT_DIR}/panic_open.ko")
	STAGE_DIR=${STAGE_ROOT}/${MODULE_SHA}
	install -d -m 2770 "${STAGE_DIR}" || fail "cannot create ${STAGE_DIR}"
	install -m 0640 "${SCRIPT_DIR}/panic_open.ko" \
	    "${SCRIPT_DIR}/panic_open.ko.debug" "${STAGE_DIR}/" || \
	    fail "cannot stage module pair"
	STAGED_MODULE=${STAGE_DIR}/panic_open.ko

	ensure_vm
	echo "Waiting for SSH..."
	wait_for_ssh || fail "guest did not become reachable"
	bhyve-lab vm ssh "${VM}" -i "${IDENTITY}" -- \
	    /sbin/kldunload panic_open >/dev/null 2>&1 || true
	bhyve-lab vm push "${VM}" "${SCRIPT_DIR}/panic_open.ko" \
	    /tmp/panic_open.ko -i "${IDENTITY}" >/dev/null || fail "module upload failed"
	bhyve-lab vm ssh "${VM}" -i "${IDENTITY}" -- \
	    /sbin/kldload /tmp/panic_open.ko >/dev/null || fail "module load failed"
	bhyve-lab vm ssh "${VM}" -i "${IDENTITY}" -- \
	    /bin/test -c /dev/panic_open >/dev/null || fail "device node was not created"
	if [ "${ENABLE_DDB}" = true ]; then
		debugger_policy=1
	else
		debugger_policy=0
	fi
	bhyve-lab vm ssh "${VM}" -i "${IDENTITY}" -- \
	    /sbin/sysctl debug.debugger_on_panic="${debugger_policy}" >/dev/null || \
	    fail "could not configure debugger-on-panic policy"
	DEBUGGER_ON_PANIC=$(bhyve-lab vm ssh "${VM}" -i "${IDENTITY}" -- \
	    /sbin/sysctl -n debug.debugger_on_panic) || \
	    fail "could not read debugger-on-panic policy"
	write_receipt

	echo "Driver deployed; no panic was triggered."
	echo "  build:             ${BUILD_ID}"
	echo "  device:            /dev/panic_open"
	echo "  debugger_on_panic: ${DEBUGGER_ON_PANIC}"
	echo "  receipt:           ${RECEIPT}"
	if [ -n "${ACTIVE_GDB_PORT}" ]; then
		echo "  GDB listener:      127.0.0.1:${ACTIVE_GDB_PORT}"
	fi
	echo "Monitor in another terminal:"
	echo "  $0 watch --name ${VM}"
	echo "The sample test that opens the driver is:"
	echo "  bhyve-lab vm ssh ${VM} -i ${IDENTITY} -- /bin/dd if=/dev/panic_open of=/dev/null bs=1 count=1"
}

panic_notice()
{
	printf '\a\n*** KERNEL PANIC DETECTED in %s (build %s) ***\n' \
	    "${VM}" "${BUILD_ID}" >&2
	echo "Serial capture is still active. Do not restart or clean the VM." >&2
	if [ "${DEBUGGER_ON_PANIC}" = 1 ]; then
		echo "DDB was requested. Attach now with:" >&2
		echo "  bhyve-lab vm console ${VM}" >&2
		echo "At the db> prompt, inspect first; run 'dump' before 'reset' or 'reboot'." >&2
	else
		echo "The guest is configured to dump automatically." >&2
	fi
	if [ -n "${ACTIVE_GDB_PORT}" ]; then
		echo "A bhyve GDB listener was configured on 127.0.0.1:${ACTIVE_GDB_PORT}." >&2
		echo "It is a limited live-debugging transport; serial/DDB remains authoritative." >&2
	fi
}

watch_driver()
{
	load_receipt
	echo "Watching ${VM} for build ${BUILD_ID}; press Ctrl-C to stop watching."
	panic_seen=false
	while :; do
		status=$(bhyve-lab --json run status "${VM}") || fail "could not read VM status"
		phase=$(printf '%s\n' "${status}" | json_string phase)
		logs=$(bhyve-lab --json vm logs "${VM}" --lines 1000) || \
		    fail "could not read serial logs"
		if printf '%s\n' "${logs}" | grep -F "panic:" | \
		    grep -F "build=${BUILD_ID}" >/dev/null; then
			if [ "${panic_seen}" = false ]; then
				panic_notice
				panic_seen=true
			fi
			if [ "${phase}" = stopped ]; then
				if printf '%s\n' "${logs}" | grep -F "Dump complete" >/dev/null; then
					echo "Dump complete and VM stopped. Recover explicitly with:" >&2
					echo "  $0 recover --name ${VM}" >&2
					return 0
				fi
				echo "VM stopped before 'Dump complete'; evidence was retained." >&2
				echo "Inspect serial logs before attempting collection or restart." >&2
				return 2
			fi
		elif [ "${phase}" = stopped ]; then
			printf '\a\n*** VM %s STOPPED without this build ID in its panic log ***\n' \
			    "${VM}" >&2
			echo "Treat this as an unexpected stop and inspect logs before recovery." >&2
			return 2
		fi
		sleep "${POLL_SECONDS}"
	done
}

recover_driver()
{
	load_receipt
	status=$(bhyve-lab --json run status "${VM}") || fail "could not read VM status"
	phase=$(printf '%s\n' "${status}" | json_string phase)
	[ "${phase}" = stopped ] || fail "VM must be stopped before dump collection"
	logs=$(bhyve-lab --json vm logs "${VM}" --lines 1000) || fail "could not read logs"
	printf '%s\n' "${logs}" | grep -F "panic:" | \
	    grep -F "build=${BUILD_ID}" >/dev/null || \
	    fail "serial log does not identify deployed build ${BUILD_ID}"
	printf '%s\n' "${logs}" | grep -F "Dump complete" >/dev/null || \
	    fail "serial log does not contain 'Dump complete'"

	echo "Extracting the completed dump into host artifacts..."
	collection=$(bhyve-lab --json run collect "${VM}") || fail "dump collection failed"
	ARTIFACT_DIR=$(printf '%s\n' "${collection}" | json_string data)
	[ -n "${ARTIFACT_DIR}" ] || fail "collection response had no artifact path"
	bhyve-lab vm start "${VM}" >/dev/null || fail "VM restart failed"
	wait_for_ssh || fail "rebooted guest did not become reachable"

	echo "Analyzing with the matching module symbols..."
	analysis=$(bhyve-lab --json run analyze "${VM}" \
	    --module "${STAGED_MODULE}") || fail "kgdb analysis failed"
	REPORT=$(printf '%s\n' "${analysis}" | json_string data)
	[ -n "${REPORT}" ] || fail "analysis response had no report path"
	grep -F "panic_open_open" "${REPORT}" >/dev/null || \
	    fail "kgdb report does not contain panic_open_open"
	grep -F "${BUILD_ID}" "${REPORT}" >/dev/null || \
	    fail "kgdb report does not identify build ${BUILD_ID}"

	echo "Crash recovery succeeded."
	echo "  build:    ${BUILD_ID}"
	echo "  artifact: ${ARTIFACT_DIR}"
	echo "  report:   ${REPORT}"
	echo "  VM:       ${VM} (running)"
}

run_demo()
{
	deploy_driver
	if [ "${ASSUME_YES}" != true ]; then
		printf 'Opening /dev/panic_open will panic %s. Continue? [y/N] ' "${VM}"
		read answer
		case ${answer} in
		y|Y|yes|YES) ;;
		*) echo "Cancelled; the running VM and loaded module were retained."; return ;;
		esac
	fi
	echo "Syncing the guest filesystem, then intentionally opening the device..."
	bhyve-lab vm ssh "${VM}" -i "${IDENTITY}" -- /bin/sync >/dev/null || \
	    fail "guest sync failed"
	bhyve-lab vm ssh "${VM}" -i "${IDENTITY}" -- \
	    /bin/dd if=/dev/panic_open of=/dev/null bs=1 count=1 >/dev/null 2>&1 || true
	watch_driver
	recover_driver
}

if [ "$#" -gt 0 ]; then
	case $1 in
	deploy|watch|recover|demo) COMMAND=$1; shift ;;
	esac
fi

while [ "$#" -gt 0 ]; do
	case $1 in
	--ddb) ENABLE_DDB=true ;;
	--gdb-port) shift; [ "$#" -gt 0 ] || fail "--gdb-port needs a value"; GDB_PORT=$1 ;;
	--yes) ASSUME_YES=true ;;
	--name) shift; [ "$#" -gt 0 ] || fail "--name needs a value"; VM=$1 ;;
	--template) shift; [ "$#" -gt 0 ] || fail "--template needs a value"; TEMPLATE=$1 ;;
	--symbols) shift; [ "$#" -gt 0 ] || fail "--symbols needs a value"; SYMBOLS=$1 ;;
	--kernel-build) shift; [ "$#" -gt 0 ] || fail "--kernel-build needs a value"; KERNBUILDDIR=$1 ;;
	--identity) shift; [ "$#" -gt 0 ] || fail "--identity needs a value"; IDENTITY=$1 ;;
	--stage-root) shift; [ "$#" -gt 0 ] || fail "--stage-root needs a value"; STAGE_ROOT=$1 ;;
	--poll-seconds) shift; [ "$#" -gt 0 ] || fail "--poll-seconds needs a value"; POLL_SECONDS=$1 ;;
	-h|--help) usage; exit 0 ;;
	*) usage >&2; fail "unknown argument: $1" ;;
	esac
	shift
done

validate_options
case ${COMMAND} in
deploy) deploy_driver ;;
watch) watch_driver ;;
recover) recover_driver ;;
demo) run_demo ;;
esac
