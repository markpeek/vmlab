# panic_open device-driver example

This example models the normal device-driver loop: build a new KLD, upload and
load it in a disposable VM, then run tests independently. A crash is an
unexpected event that requires an explicit debugging or dump decision; deploy
does not wait for or trigger one.

`panic_open.ko` provides a deliberately simple test case. It creates root-only
`/dev/panic_open` and panics on the first open with a unique build ID.

## Deploy and test

Deploy the current build and return as soon as it is loaded:

```text
./run-example.sh deploy
```

The command prints the build ID, device, debugger policy, deployment receipt,
and a suggested watcher command. Run the watcher in a separate terminal while
running tests:

```text
./run-example.sh watch
```

For this sample, the test that exposes the bug is simply an open:

```text
bhyve-lab vm ssh panic-open-lab -i "$HOME/.ssh/bhyve-lab" -- \
  /bin/dd if=/dev/panic_open of=/dev/null bs=1 count=1
```

In a real driver project, replace that command with the normal test suite.
The watcher rings the terminal bell and prints a prominent notice when serial
capture identifies a panic from the deployed build.

## Choose the panic behavior

The default guest policy automatically writes the configured dump. The
watcher waits for `Dump complete` and a stopped VM, then tells you to recover:

```text
./run-example.sh recover
```

Recovery is intentionally separate. It verifies the completed dump, collects
and clears it, reboots the guest, and analyzes the core with the exact staged
`.ko`/`.ko.debug` pair.

To stop in DDB on a panic, deploy with:

```text
./run-example.sh deploy --ddb
```

When the watcher reports the panic, attach through the console broker:

```text
bhyve-lab vm console panic-open-lab
```

Inspect state at `db>`, then run `dump` before `reset` or `reboot`. Do not run
`recover` until serial output contains `Dump complete` and the VM has stopped.

For bhyve's limited live GDB transport, specify a loopback port when creating
a new VM:

```text
./run-example.sh deploy --name panic-open-gdb --gdb-port 2345
```

The GDB port is fixed when the VM is created. Existing VMs without that port
are rejected rather than silently recreated. Prefer serial/DDB and crash dumps
for normal kernel panic analysis; bhyve GDB has important architectural
limitations documented in the main user guide.

## Repeatable demonstration

The original all-in-one crash demonstration remains explicit:

```text
./run-example.sh demo
```

It deploys, prompts before opening the sample device, watches the crash, and
recovers. Use `demo --yes` only for intentional unattended crash validation.

## Defaults and retained state

The default VM is `panic-open-lab`, using template `freebsd-15-ufs`, symbol set
`generic-15`, kernel build directory
`/usr/obj/usr/src/amd64.amd64/sys/GENERIC`, and SSH identity
`$HOME/.ssh/bhyve-lab`. Use `--help` for overrides.

Each deploy stages the loadable module and detached debug file under the
controller's allowed import root by module SHA-256. A small per-VM receipt
binds later watch and recovery commands to that exact build.

The stable VM is reused only when its template, symbol set, and requested GDB
configuration match. A stopped VM is never reused because it may contain
uncollected evidence. Successful recovery leaves the VM running; failures
leave evidence untouched.

The host import directory must be writable by trusted lab users:

```text
sudo install -d -o root -g bhyvelab -m 2770 \
  /var/tmp/bhyve-lab-imports
```

The kernel build must match the registered guest kernel.
