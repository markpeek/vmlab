# vmlab Product Requirements

## 1. Purpose

`vmlab` gives AI coding agents and trusted local operators a constrained way
to create disposable FreeBSD and Linux virtual machines, exercise kernels and
device drivers, preserve kernel panics, and perform repeatable postmortem
analysis.

The product exists to make privileged kernel-debugging automation safer and
more reproducible than granting an agent unrestricted shell access to bhyve or
QEMU, file/ZFS storage, network interfaces, mounts, and crash-dump tools.

## 2. Product goals

The product must:

- Run disposable FreeBSD and Linux kernel-debugging workloads on a local
  FreeBSD/bhyve or Linux/QEMU-KVM host.
- Offer the same commands, protocol and agent workflow on every supported
  host and guest pairing, and report what a host supports rather than letting
  clients discover limits through failures.
- Expose a narrow, structured interface suitable for both people and AI coding agents.
- Keep privileged resource management inside a validating controller.
- Preserve serial output even when the guest network or kernel fails.
- Use SSH for routine guest commands and file transfer while the guest is
  healthy.
- Store crash dumps separately from the guest system disk.
- Bind every analysis to the exact registered kernel manifest.
- Keep normal driver deployment and test execution independent from crash
  recovery, while making controlled panic demonstrations reproducible.
- Notify the operator when serial capture detects a panic and present the
  choice to inspect with DDB/live GDB or complete and collect a dump or guest
  memory image.
- Reject ambiguous or unsafe resources rather than guessing.

## 3. Users and primary scenarios

### 3.1 Kernel and driver developer

A developer imports a known FreeBSD or Linux image, registers a matching
kernel build, loads or exercises a driver, reproduces a fault, and examines
the resulting core dump.

### 3.2 Agent-operated debugging session

An AI coding agent follows the installed `vmlab` skill and invokes only the
structured client. The controller enforces lifecycle, path, dataset, device, and
passthrough constraints independently of the model.

### 3.3 Lab administrator

An administrator configures the hypervisor, storage backend and root, trusted
group, import roots, host SSH public keys, private network, firmware, analyzers,
kernel retention, and optional PCI passthrough allowlist, software TPM, guest
package proxy and arm64 emulation.
The administrator can audit durable VM, template, kernel, and artifact state.

## 4. Functional requirements

### 4.1 Host readiness

The client must report whether required programs, firmware, selected storage, SSH
key material, and kernel facilities are available. Kernel facilities must pass
whether provided by a loaded module or compiled into the kernel.

The supported host and guest matrix is:

| Host \ Guest | FreeBSD guest | Linux guest |
|---|---|---|
| FreeBSD/amd64, bhyve | mount provisioning; dump disk, `savecore`, kgdb | seed provisioning, one provisioning reboot into the delivered kernel; kdump, crash |
| Linux/amd64, QEMU/KVM | seed provisioning, one provisioning reboot; dump disk, built-in reader, kgdb | seed provisioning, direct kernel boot; guest memory or kdump, crash |

Required host facilities:

| Host | Required |
|---|---|
| FreeBSD | vmm, nmdm, bridge, tuntap (built in or loaded) |
| Linux | `/dev/kvm`, `/dev/net/tun`, QEMU 7.2 or later, OVMF, iproute2; `losetup` and `findmnt` for file storage |

On Linux, `host doctor` reports IP forwarding, bridge netfilter and the
`vfio-pci` binding of allowlisted devices. It never changes them.

`host doctor` must also return a capabilities block naming the hypervisor,
host OS, storage backend, guest operating systems, dump methods, installed
analyzers, gdb-stub support, TPM support, and how each guest architecture
runs (hardware or emulated). A missing analyzer is reported but does not
make the host unready.

### 4.2 Template management

The controller must import raw disk images only from configured import roots.
Each template records its guest OS and architecture. Supported guest formats
are amd64 UEFI images (and FreeBSD/arm64, §4.10, and FreeBSD/i386, §4.11): FreeBSD with GPT and a UFS root filesystem, and Linux images with
cloud-init's NoCloud data source. A Linux template must record the `root=`
device for direct kernel boot. A FreeBSD template used with seed provisioning
must contain the `vmlab` rc.d hook.

An imported template must be stored as a private raw file for the file backend,
or as a ZFS volume and immutable ready snapshot. VM preparation must never modify
the template. Removal must apply ownership and confirmation rules.

### 4.3 Kernel management

The controller must accept either a host kernel build tree or a kernel
bundle, for a declared guest OS. A FreeBSD registration must contain a
bootable `kernel`, matching `kernel.debug`, and any required module and
module-debug files. A Linux registration must contain a `bzImage` and a
matching `vmlinux`, and may contain `System.map`, the kernel configuration, an
initrd and an installed module tree; the kernel release is recorded.
A VM's template and kernel must have the same guest OS and architecture.

Files must be copied into a controller-owned content store and hashed. The
store keeps one copy of each file, keyed by SHA-256. Directory compatibility
symlinks may be ignored, but kernel and module artifact symlinks must be
rejected. A stable manifest hash must identify each kernel.

The controller must refuse a build tree caught during or after a failed
build. A FreeBSD kernel or module must match the CRC in its
`.gnu_debuglink`. A Linux `bzImage` must match the module release. A kernel
larger than `build_max_bytes` (default 4G) must be refused.

A named kernel is registered with `kernel register` and removed with
`kernel remove`. Removal must be refused while a VM uses it.

### 4.4 Builds and generations

A VM boots either a named kernel (`--kernel`) or follows a build tree
(`--build`). `vm build` takes a new generation from the tree when it has
changed. Only changed files are stored. The next start boots the newest
generation.

- `vm generations` lists a VM's generations, with how many files each changed.
- `vm start --generation N` boots an earlier generation, which becomes
  current.
- `vm generation pin` keeps a generation as a named kernel.
- `vm set-kernel` switches a stopped VM to another named kernel or build.

Retention must keep the `generations_retain` newest generations (default 5),
plus the current and last-booted ones. A stored file must be kept while any
named kernel, generation or collected run lists it. Other stored files are
removed.

### 4.5 VM lifecycle

The product must support create, start, status, graceful stop, forced stop,
reset, destroy, console access, and bounded logs.

Each VM must receive:

- An owned storage directory or ZFS container filesystem.
- An independent system-disk file copy or cloned system-disk ZVOL.
- A separate raw dump file or dump ZVOL.
- A deterministic host-only IPv4 address and a deterministic MAC address.
- A unique tap interface and nmdm console unit (bhyve) or private serial
  socket (QEMU).
- A selected kernel, guest OS, architecture, hypervisor, provisioning mode
  and dump method.
- On QEMU, a persistent UEFI variable store.
- Optionally, a software TPM (§4.8).
- Durable controller state and runtime logs.

Before every start, the controller must deliver the VM's kernel and the
managed hostname, network, SSH and dump settings. It edits the UFS root
directly only for a FreeBSD guest on a FreeBSD host; every other pairing uses
generated seed and payload disks that the guest applies at boot. A VM's
recorded hypervisor must match the host's.

Restarting a stopped VM must be idempotent with respect to bridge membership,
guest configuration, console resources, and supervisor state. Each stop must
record a portable exit reason with the raw exit status. The reasons are
`poweroff`, `reboot`, `halt`, `crash`, `panic`, `forced`, `signal`,
`suspend`, `error` and `tpm-exited`. `tpm-exited` means the VM's TPM process
did not start, or ended before the VM.

### 4.6 Hybrid guest access

SSH must be the normal guest-control channel. The client must support:

- Executing commands as root with a configured key.
- Copying local files or directories into the guest.
- Copying guest files or directories to the host.

The root daemon must inject only public keys: the host's configured keys and
the key of the user who created the VM, which that user's client sends. It
must refuse `authorized_keys` options in either, and refuse to create a VM no
key would reach unless the request accepts that. The private key must remain
with the unprivileged client, and the daemon must not read a path a lab user
names to find a key. Root SSH access must be key-only.

Serial must be the out-of-band channel. A single broker must exclusively own
the host side of each nmdm pair or QEMU serial socket, log all guest output
from the start of boot, and permit at most one interactive writer.
Interactive access must not interrupt serial capture.

### 4.7 Crash workflow

A disposable run must combine VM creation and startup. Each VM has one dump
method, chosen at creation from those its host and guest support:

- `dump-disk` (FreeBSD guests): the guest kernel writes to the dedicated dump
  disk.
- `guest-memory` (Linux guests on QEMU, the default there): a pvpanic device
  pauses the panicked guest, which keeps running until its memory is saved.
- `kdump` (Linux guests; the default on bhyve): a capture kernel writes a
  vmcore to an ext4 filesystem on the dump disk.

For `dump-disk` and `kdump`, collection must:

1. Refuse to proceed while the VM is running.
2. Preserve the dump using a durable raw-file copy or ZFS snapshot.
3. Extract into a unique artifact directory: `savecore -k` on FreeBSD hosts, a
   built-in kernel-dump reader on Linux hosts, or, for kdump, a read-only
   mount that copies only the newest crash directory written since the VM
   started.
4. Verify nonempty core output (and info output for FreeBSD) before clearing
   the live dump header.
5. Preserve VM state, serial and hypervisor logs, collection metadata, and
   the kernel manifest.
6. Retain the pre-extraction snapshot if extraction, verification, or clearing
   fails.

For `guest-memory`, collection must require a running VM, write a
kdump-compressed core over QMP, verify its signature, and only then force-stop
the guest.

Analysis must select the recorded debug kernel (`kernel.debug` or `vmlinux`)
and newest matching artifact directory, run noninteractive kgdb (FreeBSD) or
crash (Linux) commands, and write a text report plus an analysis manifest that
names the analyzer and whether the result is conclusive. When the analyzer is
not installed, analysis must fail with a message naming the collected run,
which remains ready for offline analysis.

Analysis must optionally accept one or more module paths from allowed import
roots. A FreeBSD `.ko` requires a sibling `.ko.debug`; for Linux the sibling
is optional. All files must be copied and hashed in the artifact before the
analyzer loads the modules.

`run export` must copy the run's kernel files into the run directory, so the
run can be analyzed on another host.

### 4.8 TPM

A VM created with `--tpm swtpm` has a TPM 2.0 device. A template can set the
default. The supervisor runs one `swtpm` process for each hypervisor run.

- TPM state must persist across starts and guest reboots.
- No two VMs may share TPM state. Each VM's state starts empty.
- Destroying a VM must destroy its TPM state.
- `vm tpm reset` returns a stopped VM's TPM to its manufactured state. A
  non-disposable VM requires `--confirm`.
- `host doctor` must fail the TPM check only when `swtpm` is missing and a VM
  or template asks for a TPM.

### 4.9 Guest package access

Guest package access is optional and off by default. The administrator runs
an HTTP proxy on the bridge address and sets `guest_proxy` to it. Guests
still have no route off the lab network and no DNS.

- The controller must only tell guest programs where the proxy is. It
  rewrites these settings at every start, and removes them when
  `guest_proxy` is unset.
- `host doctor` must fetch a probe URL through the proxy.

### 4.10 arm64 emulation (experimental)

FreeBSD/arm64 guests can run on an amd64 host under QEMU software emulation.
It is off by default and requires `allow_emulation = true`. Emulation is not
a security boundary.

- The controller must choose how a VM runs: hardware virtualization for the
  host's architecture, emulation for others.
- Emulated VMs must refuse 9P shares, passthrough and a TPM.

### 4.11 i386 guests

FreeBSD/i386 guests can run under bhyve on an amd64 FreeBSD host.

- The controller must boot them with bhyveload, since bhyve's UEFI firmware
  is 64-bit.
- i386 VMs must refuse a TPM and a GDB stub.
- Starting one must fail with the fix when the host traps split locks for
  new processes (`hw.splitlock_force=1`).

### 4.12 Output formats

All controller operations must support JSON responses containing `ok`,
`message`, and optional `data`. Human-oriented output must remain available;
`host doctor` must render a readable table by default.

## 5. Safety and security requirements

- The controller daemon must run as root and listen on a Unix socket writable
  only by the configured trusted group.
- The client must not accept arbitrary privileged shell fragments.
- Subprocesses must be invoked with internally constructed argument arrays.
- Names, paths, datasets, interface names, PCI selectors, ports, and process
  identities must be validated before use.
- Storage destruction must be restricted to controller-owned descendants of the
  configured lab root. File storage must reject symlink escapes and unsafe image
  hard links, use complete durable copies, and detach temporary md devices safely.
- Non-disposable VM destruction must require explicit confirmation.
- PCI passthrough must require an administrator allowlist and host boot-time
  reservation (bhyve) or `vfio-pci` binding (QEMU).
- QEMU control and serial sockets must not be reachable by the lab group;
  QEMU must run sandboxed.
- GDB listeners must bind to loopback and require tunneling for remote use.
- Unknown state transitions must stop the workflow and preserve evidence.
- A dump device must not be cleared or reused before successful collection.
- Analysis must not be reported as conclusive when the dump or kernel debug
  files cannot be read reliably.

Membership in the configured group grants significant lab authority. It must
be limited to trusted users.

## 6. Reliability and observability requirements

- Durable JSON state must be written atomically.
- VM process identity must be verified (procstat on FreeBSD, `/proc` on
  Linux), including an installed supervisor executable that was replaced while
  its process remained running.
- Detached helpers must close inherited client descriptors.
- Startup must wait for console-broker and VM-supervisor readiness.
- Serial, broker, and hypervisor logs must be available through bounded log
  reads.
- Partial startup must be diagnosable without direct privileged commands.
- Disposable resources must use collision-free names, addresses, console
  units, interfaces, datasets, snapshots, and artifact directories.

## 7. Acceptance criteria

The product is accepted for a host and guest pairing when it can demonstrate
all of the following on that pairing:

1. `host doctor` reports a ready host with built-in or modular facilities and
   accurate capabilities.
2. A verified raw guest image imports as a reusable file or ZFS template.
3. A matching kernel build registers with a stable kernel manifest.
4. A disposable VM boots with an independent disk and separate dump device.
5. SSH command execution and SCP push/pull succeed with a dedicated key.
6. Serial output remains complete while an interactive console is attached.
7. A controlled guest panic writes a dump, or pauses for a guest-memory dump,
   and is visible in serial logs.
8. The dump is collected before reuse of the dump device.
9. The guest can be restarted and reached over SSH.
10. kgdb or crash resolves the recorded panic and useful stack frames with the
    recorded kernel, or the run is reported ready for offline analysis when
    the host has no analyzer for that guest.
11. Automated tests, go vet, and golangci-lint pass without warnings.

## 8. Current non-goals

The current release does not provide:

- Cross-host or multi-tenant control.
- An MCP server or remote network API.
- NAT, DHCP, or Internet access for guests, other than the optional package
  proxy.
- Installer orchestration or ISO installation.
- ZFS-root guest modification.
- Durable bhyve or QEMU checkpoint compatibility guarantees.
- libvirt or other hypervisor-manager integration.
- Non-amd64 hosts.
- Non-amd64 guests, except experimental FreeBSD/arm64 under emulation and
  FreeBSD/i386 on bhyve.
- Guests other than FreeBSD and Linux.
- Long-lived service VMs; every VM is a lab VM under these rules.
- Unrestricted host administration.
- Automatic diagnosis that substitutes for a kernel developer's judgment.

An MCP adapter may be added later as a thin translation layer if remote
control, multiple clients, or richer asynchronous tool sessions become a real
requirement. Privileged policy must remain in the controller.
