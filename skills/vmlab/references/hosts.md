# Hosts and Hypervisors

`host doctor` reports `capabilities.hypervisor`. The commands are the same
on both hosts; the behavior below differs.

| | FreeBSD host, bhyve | Linux host, QEMU/KVM |
|---|---|---|
| Guest serial | COM1 on an nmdm pair | 16550 UART on a chardev socket |
| Guest preparation | FreeBSD: UFS root edited from the host. Linux: seed disk | Seed disk for every guest |
| Linux kernel boot | Installed as the boot loader's default, then one provisioning reboot | Direct kernel boot of `bzImage` |
| Default dump method | FreeBSD `dump-disk`, Linux `kdump` | FreeBSD `dump-disk`, Linux `guest-memory` |
| Panicked guest | Dumps, reboots, and the VM stops | With `guest-memory`, the VM pauses (`guest_state: "guest-panicked"`); otherwise as on bhyve |
| Graceful stop | SIGTERM to bhyve (ACPI power button) | QMP `system_powerdown` |
| Force stop | `bhyvectl --force-poweroff` | QMP `quit` |
| `vm reset` | `bhyvectl --force-reset`; the VM stops with `exit_reason: reboot` | QMP `system_reset`; the VM stops with `exit_reason: reboot`, except during a FreeBSD guest's provisioning reboot, when it restarts in place |
| Live debugger | `-G 127.0.0.1:PORT` (bhyve gdb stub) | `-gdb tcp:127.0.0.1:PORT` (QEMU gdbstub) |
| Statistics | libvmmapi per-vCPU counters | KVM per-vCPU counters from QMP `query-stats` |
| Passthrough selector | `B/S/F` | `DDDD:BB:SS.F`, bound to vfio-pci |

## Exit reasons

`vm status` reports `exit_reason`:

- `reboot`: the guest rebooted. A reboot ends the VM on both hypervisors, so
  a panic followed by an automatic reboot appears here.
- `poweroff`: the guest powered off, or a graceful `vm stop` completed.
- `halt`: bhyve only.
- `crash`: bhyve triple fault.
- `panic`: QEMU saw the guest's pvpanic notification, including after
  `run collect` stopped a paused guest.
- `forced`: QEMU was stopped through `vm stop --force` or collection.
- `signal`: the hypervisor was killed by a signal.
- `suspend`: bhyve only.
- `tpm-exited`: the VM's swtpm didn't start, or ended while the guest ran. Check `vm logs`
  (`tpm`). bhyve exits with status 1 when its TPM goes away, so this reason
  replaces the `poweroff` that status would otherwise mean.
- `error`: the hypervisor failed. Check `vm logs` (`hypervisor`).

`exit_status` keeps the raw code. bhyve uses 0 reboot, 1 poweroff, 2 halt,
3 triple fault, 4 error and 5 suspend; QEMU exits 0 after a normal shutdown.

## Provisioning reboot

A guest that must boot a delivered kernel through its own boot loader installs
it and reboots once. That is a FreeBSD guest on QEMU, or a Linux guest on
bhyve. The guest marks this reboot on its dump disk, and the supervisor
continues the VM for a marked reboot only. `vm status` stays `running`
throughout. Expect the serial log to show two boots when the kernel changes.
Any other reboot, such as after a panic, still ends the VM.

## Live debugging notes

- bhyve's stub allows one debugger, exposes only general-purpose registers,
  and needs Intel MTRAP for stepping.
- QEMU's gdbstub supports breakpoints, stepping and all registers. For Linux
  guests, load `vmlinux` and the kernel's `scripts/gdb` helpers (`lx-dmesg`,
  `lx-symbols`).
- In both cases, attach only to `127.0.0.1:PORT` from the host, or through
  an SSH tunnel.
