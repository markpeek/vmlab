# FreeBSD Guest Kernel Debugging

## Choose the evidence path

Use SSH for routine commands, module transfer, and tests while the guest is
healthy. A panic is not implied by deployment. Expect the SSH connection to
disappear if a test panics the guest.

Use serial capture for boot progress, panic text, and interactive DDB. The lab
connects the guest's COM1 to an nmdm pair on bhyve, or to a broker-owned
socket on QEMU. One broker exclusively owns the host end, continuously records
it, and multiplexes a single interactive client without splitting serial bytes
between readers.

Use the dedicated guest dump disk for postmortem analysis. It remains separate
from the system disk and driver-under-test storage. The guest configures
`dumpdev=/dev/vtbd1` on both hypervisors. Collection preserves a ZFS
snapshot or raw dump copy before the dump header is touched. On FreeBSD hosts
it extracts with `savecore`; on Linux hosts it uses a built-in
savecore-compatible reader.

Use the gdb stub (`--gdb-port`) only for live debugging that truly needs
pause, register/memory access, or breakpoints. QEMU's gdbstub is complete.
bhyve's `-G` server is not a complete FreeBSD kernel debugger transport:

- one debugger may attach;
- only general-purpose registers are available;
- memory uses the current vCPU's virtual address translation;
- stepping requires supported Intel MTRAP behavior;
- continuing over breakpoints can be disturbed by guest timer interrupts.

## Crash triage order

1. Notify the user when serial capture reports `panic:` or an unexpected stop.
2. Preserve the choice between interactive DDB, an already configured live
   GDB endpoint, and a dump. Do not automatically reboot or collect while the
   user may need the live debugger.
3. If using DDB, inspect state and run `dump`; wait for `Dump complete` before
   rebooting. Record the serial lines and the VM's `exit_reason`.
4. Collect before starting another attempt only after the dump is complete and
   the VM is stopped.
5. Verify `collection.json` reports successful extraction, verification, and
   clearing, and retain the dump snapshot name or raw-copy path.
6. Verify the symbol manifest hash identifies the kernel installed into the
   clone.
7. Read `kgdb.txt`: panic string, selected/current thread, all threads, then
   full backtraces.
8. For an out-of-tree driver, analyze with `--module DRIVER.ko` so its copied,
   hashed `.ko`/`.ko.debug` pair is loaded before the backtrace. On a Linux
   host without a FreeBSD `kgdb`, report the run directory for offline
   analysis instead.
9. Identify the earliest driver-owned frame above trap/panic machinery. Check
   other threads for lock, interrupt, taskqueue, or teardown context.
10. If symbols are missing, frames are corrupt, or `conclusive` is false,
   report the analysis as inconclusive and retain all raw artifacts.

## Manual-page constraints

`bhyvectl` checkpoints are diagnostic conveniences, not durable archives; the
snapshot format has no compatibility guarantee. `bhyve` exit status 0 means
reboot, 1 poweroff, 2 halt, 3 triple fault on amd64, 4 error, and 5 suspend.
Serial TCP and VNC endpoints can expose guest access, so the controller uses
local devices and loopback debugging endpoints by default.

Relevant manuals are `bhyve(8)`, `bhyve_config(5)`, `bhyvectl(8)`,
`bhyveload(8)`, `nmdm(4)`, `ddb(4)`, `gdb(4)`, `dumpon(8)`, `savecore(8)`, and
`kgdb(1)`.
