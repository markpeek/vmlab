# Command Reference

## Host and inventory

For a fresh installation, `bhyve-lab host init --confirm` creates only the
administrator-configured storage root (file directory or ZFS dataset). Require `host doctor` to pass afterward
before importing inputs or starting VMs.

```text
bhyve-lab --json host doctor
bhyve-lab --json template list
bhyve-lab --json symbols list
```

## Register inputs

The controller accepts imports only below `allowed_import_roots`.

```text
bhyve-lab --json template import NAME /approved/path/disk.raw
bhyve-lab --json symbols register NAME /usr/obj/.../sys/KERNEL \
  --kind host-build
bhyve-lab --json symbols register NAME /approved/path/bundle \
  --kind bundle
```

A symbol source must contain `kernel`, `kernel.debug`, and any required
`*.ko`/`*.ko.debug` pairs. Files are copied into controller storage and hashed.

## VM lifecycle

```text
bhyve-lab --json vm create NAME --template TEMPLATE --symbols SYMBOLS \
  --disposable
bhyve-lab --json vm create NAME --template TEMPLATE --symbols SYMBOLS \
  --disposable --share-9p
bhyve-lab --json vm start NAME
bhyve-lab --json vm status NAME
bhyve-lab --json vm stats NAME
bhyve-lab --json vm logs NAME --lines 200
bhyve-lab --json vm stop NAME
bhyve-lab --json vm destroy NAME
```

`--share-9p` creates a private host directory under the controller state root
and exposes it to that VM as `labshare`. In a FreeBSD 15 guest, load `p9fs` and
`virtio_p9fs`, then mount `labshare` with `mount -t p9fs labshare /mnt`.
The share and guest disk persist through stops and starts. Each `vm start`
copies the registered kernel and module files into guest `/boot/kernel`,
overwriting same-named files there. `vm stop` sends SIGTERM to bhyve through
its supervisor; request an orderly shutdown inside the guest when preserving
guest data.
Destroying a stopped VM removes its file-backed or ZFS system and dump disks, runtime logs,
and the share and all its contents. See the [user guide](../../../docs/03-user-guide.md#81-what-persists-through-the-lifecycle).

Non-disposable destruction requires `--confirm`. `vm stop --force`, `vm reset`,
PCI passthrough, and `--gdb-port PORT` are exceptional debugging controls.

`vm console NAME` attaches to the controller-managed serial broker. Press
Ctrl-] to detach. The broker remains the sole nmdm owner, logs all output, and
allows only one interactive writer.

Use the host-only SSH channel for commands and file transfer while the guest
is responsive:

```text
bhyve-lab vm ssh NAME [-i PRIVATE_KEY] -- COMMAND [ARG ...]
bhyve-lab vm push NAME LOCAL_PATH REMOTE_PATH [-i PRIVATE_KEY] [-r]
bhyve-lab vm pull NAME REMOTE_PATH LOCAL_PATH [-i PRIVATE_KEY] [-r]
```

These commands require `ssh_authorized_key` in the daemon configuration. They
run `ssh` or `scp` as the unprivileged client and never give the private key to
the controller.

## Crash workflow

```text
bhyve-lab --json run start NAME --template TEMPLATE --symbols SYMBOLS
bhyve-lab --json run status NAME
bhyve-lab --json run collect NAME
bhyve-lab --json run analyze NAME [--module /approved/path/driver.ko]...
bhyve-lab --json run clean NAME
```

Keep deployment/testing separate from recovery. Monitor `run status` and
bounded `vm logs` output in another process. When `panic:` appears, notify the
user and do not automatically reboot or collect: the user may need `vm
console` for DDB or an already configured loopback GDB endpoint. Collect only
after serial contains `Dump complete` and the VM is stopped.

`run collect` preserves a ZFS snapshot or raw dump copy before calling `savecore -k`, verifies
nonempty core and info output, and only then clears the live dump header. `run
analyze` selects the recorded `kernel.debug` and produces `kgdb.txt` plus an
analysis manifest in the newest matching artifact directory. Each optional
`.ko` needs a sibling `.ko.debug` in an allowed import root; the controller
copies and hashes both before kgdb loads them.

Every response contains `version: 1`, `ok`, `message`, and optional `data`. Treat `ok=false`
as a stopped workflow and surface `message`; do not parse human text to infer
success.
