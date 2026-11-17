# Linux Guest Kernel Debugging

## Choose the evidence path

Use SSH for routine commands, module transfer (`vm push`, then `insmod`), and
tests while the guest is healthy. Expect the SSH connection to disappear if a
test panics the guest.

Use serial capture for boot progress, oops and panic text. The kernel's
console is `ttyS0`. Direct kernel boot on QEMU adds
`console=ttyS0,115200 panic=10`; bhyve guests use the template's boot
configuration. The broker records all output to `serial.log`.

An oops is not a panic unless the guest runs with `oops=panic` (pass it with
`--kernel-args`) or `panic_on_oops=1`. Without it, a faulting driver may
leave the guest running with a tainted kernel. Then take the evidence from
`dmesg` over SSH, or force a panic only with the user's approval.

Choose a dump method when the VM is created:

- `guest-memory` (QEMU, default): the pvpanic device pauses the guest at
  panic. It requires `CONFIG_PVPANIC` and a pvpanic driver. The guest's
  memory is saved from the host, so nothing inside the guest has to work
  after the crash. If the guest has no pvpanic driver, `panic=10` reboots it
  and the VM stops. Pass `--kernel-args panic=0` to keep a crashed guest
  running for collection instead.
- `kdump` (bhyve, optional on QEMU): a capture kernel loaded with
  `crashkernel=256M` saves the vmcore to the dump disk at `/var/crash`, then
  reboots, which stops the VM. The template must have kdump-tools or
  kexec-tools installed.

Use the gdbstub (`--gdb-port`) for live debugging that needs breakpoints or
stepping. Load `vmlinux` from the symbol set and `scripts/gdb/vmlinux-gdb.py`
from the kernel tree, and boot with `nokaslr` so addresses match.

## Crash triage order

1. Notify the user when serial reports `Kernel panic`, `Oops`, `BUG:` or an
   unexpected stop. Record the exact serial lines.
2. Keep the live choice open. A `guest-panicked` QEMU guest can still be
   inspected over the gdbstub before collection.
3. Collect according to the dump method (see commands.md). Verify that
   `collection.json` reports successful extraction and verification.
4. Verify the symbol manifest hash and `release` match the kernel the guest
   ran. Check `uname -r` from earlier SSH output or the `Linux version` line
   on serial.
5. Read `crash.txt`. It contains, in order:
   - `sys`: the panic string under `PANIC:`;
   - `bt`: the panicking task;
   - `log`: the kernel ring buffer;
   - `ps`;
   - `bt -a`.
6. For an out-of-tree module, analyze with `--module DRIVER.ko`, built with
   debug info, so crash can resolve its frames.
7. Identify the earliest driver-owned frame above the exception and panic
   machinery (`asm_exc_*`, `die`, `panic`). Check other CPUs for lock holders
   or interrupt context.
8. If `conclusive` is false, symbols do not match, or frames are corrupt,
   report the analysis as inconclusive and retain all raw artifacts.

Relevant references: the kernel's `Documentation/admin-guide/kdump`,
`Documentation/admin-guide/bug-hunting.rst`, `crash(8)`, and
`qemu(1)` (`-device pvpanic`, `-gdb`).
