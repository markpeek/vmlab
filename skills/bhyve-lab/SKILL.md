---
name: bhyve-lab
description: Operate constrained, disposable FreeBSD bhyve virtual machines for kernel and device-driver testing. Use when Codex needs to create or boot a bhyve lab VM, capture its serial console, reproduce a guest kernel panic, preserve a crash dump, run kgdb postmortem analysis, or inspect a bhyve test run without issuing unrestricted privileged commands.
---

# bhyve Lab

Use only the `bhyve-lab` client for lab operations. Do not invoke `bhyve`,
`bhyvectl`, ZFS, `mdconfig`, `mount`, or `savecore` directly. The controller
validates resource ownership and records exact state transitions.

## Start a crash-capture run

1. Run `bhyve-lab --json host doctor` and stop if any check fails.
2. Inspect `template list` and `symbols list`. Register missing inputs only
   from an administrator-approved import root.
3. Start a disposable run with `run start NAME --template TEMPLATE --symbols
   SYMBOLS`.
4. Poll `run status NAME`. Use `vm logs NAME` for bounded serial and bhyve
   output; do not attach an interactive console merely to poll progress.
5. Use `vm ssh` and `vm push` for routine control and file transfer while the
   guest network is healthy. Use `vm console` only for boot recovery, panic
   capture, or interactive DDB; it connects through the exclusive console
   broker, so serial logging continues during the session.
6. Treat driver deployment and testing as separate from recovery. If a panic
   occurs, notify the user and preserve the live debugging choice: attach the
   console for DDB, use an already configured loopback GDB endpoint, or wait
   for a completed dump. Do not automatically reboot or collect while an
   interactive debugger may still be needed.
7. After serial reports `Dump complete` and the VM stops, run `run collect
   NAME`, reboot if requested, then `run analyze NAME`.
8. Report the run directory, panic string, faulting thread, first useful stack
   frames, loaded driver/module involved, and symbol-manifest hash.
9. Use `run clean NAME` only after the artifacts are verified or the user says
   they are no longer needed.

Read [commands.md](references/commands.md) before constructing commands. Read
[debugging.md](references/debugging.md) when diagnosing a panic or choosing
between serial/DDB, crash dumps, and live GDB.

## Apply safety rules

- Treat a failed or unknown state transition as evidence to inspect, not a
  reason to improvise a privileged repair.
- Never destroy a non-disposable VM without explicit user approval.
- Never enable passthrough unless the exact PCI selector is already allowlisted
  by the administrator. Passthrough also requires host boot-time reservation.
- Keep GDB listeners on loopback. Use an SSH tunnel for remote access.
- Do not open nmdm endpoints directly. The console broker must remain the sole
  owner so interactive input cannot steal bytes from panic capture.
- Prefer graceful stop. Use force poweroff or reset only when the requested
  experiment requires it or the guest cannot respond.
- Do not clear or reuse a dump device until collection has succeeded.
- Do not claim a dump matches a kernel unless its recorded symbol manifest was
  used by analysis.

## Interpret failures

- A bhyve exit does not by itself prove a guest panic. Correlate the bhyve exit
  status with serial output and dump availability.
- Preserve logs if startup partially succeeds. Socket, tap, console, firmware,
  or disk errors often precede bhyve's final message.
- Treat `kgdb` symbol warnings, unreadable cores, or a missing `panicstr` as an
  inconclusive analysis, not a clean result.
- Escalate controller safety rejections to the user or administrator. Do not
  bypass the allowlist.
