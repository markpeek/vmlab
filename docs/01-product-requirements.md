# vmlab Product Requirements

## 1. Purpose

`vmlab` provides Codex and trusted local operators with a constrained way
to create disposable FreeBSD virtual machines, exercise kernels and device
drivers, preserve kernel panics, and perform repeatable postmortem analysis.

The product exists to make privileged bhyve debugging automation safer and
more reproducible than granting an agent unrestricted shell access to bhyve,
file/ZFS storage, network interfaces, mounts, and crash-dump tools.

## 2. Product goals

The product must:

- Run disposable FreeBSD kernel-debugging workloads on a local FreeBSD bhyve
  host.
- Expose a narrow, structured interface suitable for both people and Codex.
- Keep privileged resource management inside a validating controller.
- Preserve serial output even when the guest network or kernel fails.
- Use SSH for routine guest commands and file transfer while the guest is
  healthy.
- Store crash dumps separately from the guest system disk.
- Bind every analysis to the exact registered kernel symbol manifest.
- Keep normal driver deployment and test execution independent from crash
  recovery, while making controlled panic demonstrations reproducible.
- Notify the operator when serial capture detects a panic and present the
  choice to inspect with DDB/live GDB or complete and collect a dump.
- Reject ambiguous or unsafe resources rather than guessing.

## 3. Users and primary scenarios

### 3.1 Kernel and driver developer

A developer imports a known FreeBSD image, registers a matching kernel build,
loads or exercises a driver, reproduces a fault, and examines the resulting
core dump.

### 3.2 Codex-operated debugging session

Codex follows the installed `vmlab` skill and invokes only the structured
client. The controller enforces lifecycle, path, dataset, device, and
passthrough constraints independently of the model.

### 3.3 Lab administrator

An administrator configures the storage backend and root, trusted group, import roots, SSH
public key, private network, firmware, and optional PCI passthrough allowlist.
The administrator can audit durable VM, template, symbol, and artifact state.

## 4. Functional requirements

### 4.1 Host readiness

The client must report whether required programs, firmware, selected storage, SSH
key material, and kernel facilities are available. Kernel facilities must pass
whether provided by a loaded module or compiled into the kernel.

Required facilities are bhyve/vmm, nmdm, bridge, and tuntap. The default host
configuration should not request `if_tuntap` when the running kernel already
contains it.

### 4.2 Template management

The controller must import raw disk images only from configured import roots.
The initial supported guest format is amd64 FreeBSD using UEFI, GPT, and a UFS
root filesystem.

An imported template must be stored as a private raw file for the file backend,
or as a ZFS volume and immutable ready snapshot. VM preparation must never modify
the template. Removal must apply ownership and confirmation rules.

### 4.3 Kernel and symbol management

The controller must accept either a named host kernel build or an imported
symbol bundle. A registration must contain a bootable `kernel`, matching
`kernel.debug`, and any required module and module-debug files.

Files must be copied into controller-owned storage and hashed. Directory
compatibility symlinks may be ignored, but kernel and module artifact symlinks
must be rejected. A stable manifest hash must identify the registered set.

### 4.4 VM lifecycle

The product must support create, start, status, graceful stop, forced stop,
reset, destroy, console access, and bounded logs.

Each VM must receive:

- An owned storage directory or ZFS container filesystem.
- An independent system-disk file copy or cloned system-disk ZVOL.
- A separate raw dump file or dump ZVOL.
- A deterministic host-only IPv4 address.
- A unique tap interface and nmdm console unit.
- A selected kernel and symbol set.
- Durable controller state and runtime logs.

Restarting a stopped VM must be idempotent with respect to bridge membership,
guest configuration, console resources, and supervisor state.

### 4.5 Hybrid guest access

SSH must be the normal guest-control channel. The client must support:

- Executing commands as root with a configured key.
- Copying local files or directories into the guest.
- Copying guest files or directories to the host.

The root daemon must inject only a configured public key. The private key must
remain with the unprivileged client. Root SSH access must be key-only.

Serial must be the out-of-band channel. A single broker must exclusively own
the host side of each nmdm pair, log all guest output, and permit at most one
interactive writer. Interactive access must not interrupt serial capture.

### 4.6 Crash workflow

A disposable run must combine VM creation and startup. After a panic or other
stop, collection must:

1. Refuse to proceed while the VM is running.
2. Preserve the dump using a durable raw-file copy or ZFS snapshot.
3. Run `savecore -k` into a unique artifact directory.
4. Verify nonempty core and info output before clearing the live dump header.
5. Preserve VM state, serial and bhyve logs, collection metadata, and symbol
   identity.
6. Retain the pre-extraction snapshot if extraction, verification, or clearing
   fails.

Analysis must select the recorded `kernel.debug` and newest matching artifact
directory, run noninteractive kgdb commands, and write a text report plus an
analysis manifest.

Analysis must optionally accept one or more module paths from allowed import
roots. Each `.ko` requires a sibling `.ko.debug`; both must be copied and
hashed in the artifact before kgdb loads the module symbols.

### 4.7 Output formats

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
  reservation.
- GDB listeners must bind to loopback and require tunneling for remote use.
- Unknown state transitions must stop the workflow and preserve evidence.
- A dump device must not be cleared or reused before successful collection.
- Analysis must not be reported as conclusive when the dump or symbols cannot
  be read reliably.

Membership in the configured group grants significant lab authority. It must
be limited to trusted users.

## 6. Reliability and observability requirements

- Durable JSON state must be written atomically.
- VM process identity must be verified, including an installed supervisor
  executable that was replaced while its process remained running.
- Detached helpers must close inherited client descriptors.
- Startup must wait for console-broker and VM-supervisor readiness.
- Serial, broker, and bhyve logs must be available through bounded log reads.
- Partial startup must be diagnosable without direct privileged commands.
- Disposable resources must use collision-free names, addresses, console
  units, interfaces, datasets, snapshots, and artifact directories.

## 7. Acceptance criteria

The first product release is accepted when it can demonstrate all of the
following on FreeBSD:

1. `host doctor` reports a ready host with built-in or modular facilities.
2. A verified raw FreeBSD image imports as a reusable file or ZFS template.
3. A matching kernel build registers with a stable symbol manifest.
4. A disposable VM boots with an independent disk and separate dump device.
5. SSH command execution and SCP push/pull succeed with a dedicated key.
6. Serial output remains complete while an interactive console is attached.
7. A controlled guest panic writes a dump and is visible in serial logs.
8. The dump is collected before reuse of the dump device.
9. The guest can be restarted and reached over SSH.
10. kgdb resolves the recorded panic and useful stack frames with the recorded
    symbols.
11. Automated tests, go vet, and golangci-lint pass without warnings.

## 8. Current non-goals

Version 0.1 does not provide:

- Cross-host or multi-tenant control.
- An MCP server or remote network API.
- NAT, DHCP, or automatic Internet access for guests.
- Installer orchestration or ISO installation.
- ZFS-root guest modification.
- Durable bhyve checkpoint compatibility guarantees.
- General-purpose VM hosting.
- Unrestricted host administration.
- Automatic diagnosis that substitutes for a kernel developer's judgment.

An MCP adapter may be added later as a thin translation layer if remote
control, multiple clients, or richer asynchronous tool sessions become a real
requirement. Privileged policy must remain in the controller.
