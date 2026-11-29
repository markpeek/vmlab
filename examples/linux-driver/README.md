# panic_open Linux driver example

The Linux counterpart of [`../device-driver`](../device-driver/README.md)
shows the same loop for a Linux guest: build an out-of-tree module, deploy it
into a disposable VM, test, and treat a crash as a separate recovery step.

`panic_open.ko` registers root-only `/dev/panic_open` and panics on the first
open with a unique build ID.

## Prerequisites

- A Linux template imported with `--guest-os linux --root-device ...`. See
  [guest/linux](../../guest/linux/README.md).
- A kernel build tree registered as a kernel:

  ```sh
  make modules_install INSTALL_MOD_PATH="$PWD"
  vmlab kernel register linux-debug "$PWD" --guest-os linux --kind build
  ```

- An SSH key the guest accepts: the private key in `IDENTITY`, with its
  `.pub` file beside it (or a matching key in `ssh_authorized_keys`).
- `STAGE_ROOT` inside `allowed_import_roots`, writable by lab users.

## Deploy, test, recover

```sh
KDIR=/path/to/linux ./run-example.sh deploy   # build, start VM, insmod
./run-example.sh watch                        # in another terminal
./run-example.sh trigger                      # the "test": opens the device
./run-example.sh recover                      # collect and analyze
```

On a QEMU host the default dump method is `guest-memory`. The panic pauses
the guest (`guest_state: guest-panicked`), and `watch` reports it. While it
is paused you can still attach the gdbstub, if the VM was created with
`--gdb-port`. `recover` then saves the guest's memory, stops the VM, and runs
`crash` with `vmlinux` and the staged module, so `crash.txt` resolves
`panic_open_open`.

On a bhyve host the guest uses kdump. Expect the capture kernel to save the
vmcore and the VM to stop before `recover`.

Pause-on-panic needs a pvpanic driver in the guest kernel
(`CONFIG_PVPANIC_MMIO`). Without it, the guest reboots 10 seconds after the
panic, which ends the VM, and its memory is lost. To keep a crashed guest
running for collection without pvpanic, create the VM with
`--kernel-args panic=0`.
