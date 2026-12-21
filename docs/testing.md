# Testing and native acceptance

Use local checks for build and regression verification. Native acceptance
exercises real VMs on a dedicated, prepared FreeBSD/bhyve or Linux/QEMU-KVM
host.

## Local checks

Run `make test` for unit and unprivileged subprocess tests. Run `make ci`
for formatting, module tidiness and checksum verification, vet, lint, race
and coverage tests, vulnerability checks, and production builds. It runs on
FreeBSD/amd64 or Linux/amd64, and also vets and builds the other OS with
cgo disabled. The complete checks require the development tools listed in the
[README](../README.md#development).

`make ci` does not install services or start VMs. Native acceptance is a
separate, explicit `make test-lab` run with the prerequisites below.
These local checks do no hosted CI or deployment.

## Capability checklist

All capabilities below are implemented. Unit, fake-host and unprivileged
subprocess tests run in `make ci` on either host OS. Argument builders and
parsers for both hypervisors are tested on both. Native acceptance is a
separate gate; see [Verification status](#verification-status).

| Capability | Automated coverage |
|---|---|
| Host doctor, capabilities and default/config validation | configuration, controller and CLI/daemon tests for both hypervisors |
| Merging `vmlab.toml` into the release's example (`vmlabd --merge-config`) | merge tests against the shipped example: values kept as written, unset lines commented, defaults marked or, with `--comment-defaults`, left unset, prose left alone, idempotence, refusal of a merge that changes a setting; `--output` creating a new file mode 0600 |
| Upgrade report (`vmlabd --check`: settings snapshot and drift, upgrade notes, VM checks also in doctor) | snapshot round-trip and diff tests; controller tests of changed defaults, new settings, the rc-script, guest-hook and skill notes, and VM moves and refusals; run by hand against an installed release |
| Template import/list/removal and confirmations | controller resource and subprocess tests |
| Kernel registration, builds and generations, the content store, retention and migration from symbol sets | controller and subprocess tests; Linux build trees and bundles |
| `vm set-kernel`, out-of-tree modules and `run export` | controller kernel tests for FreeBSD and Linux guests |
| Linux module trees written into ext4 roots (GPT and superblock reading, e2fsck results, debugfs sessions, unsafe guest names, hosts without depmod) | parser and exit-code tests; real images made with mkfs.ext4 and checked with e2fsck when e2fsprogs is installed |
| Template/kernel guest OS and architecture matching, dump-method and kernel-argument validation | controller tests |
| VM creation, allocation and rollback | controller exact-resource and injected-failure tests |
| Start/status/stop/reset/destroy and run lifecycle | controller dry-run, restart/PID and subprocess tests |
| bhyve and QEMU argument arrays | exact-argv tests, including QEMU option escaping |
| Guest kernel/network/dump/SSH preparation (mount) | confined mounted-directory tests |
| Seed and payload disks (cloud-init, FreeBSD hook, Linux guest script) | generated-content tests; FAT32 images read back by mtools when installed |
| QMP client | fake-socket command, event and error tests |
| Linux network, image attachment and `/proc` identity | recorded iproute2/losetup/findmnt commands and parser tests |
| Serial capture, single writer, slow reader detachment | console broker tests, nmdm device and QEMU serial socket |
| Console raw mode, restoration and Ctrl-] | real PTY detach, EOF and cancellation tests; an operator may also inspect the live console during `make test-lab` |
| Helper self-detach and pidfiles | detach subprocess tests |
| Supervisor restrictions, signals, exit reasons and durable exit | supervisor, QMP reason and real bhyve-help subprocess tests |
| SSH/SCP client and private-key boundary | argument construction; native transfers in test-lab |
| Optional 9P and loopback GDB | controller arguments and share lifecycle tests |
| `vm wait`, default SSH identities and `--ssh-option` limits | client tests with fake VM states and SSH failures |
| `run test` (detached launch, status and reboot polling, panic and hang detection, results, collection) | client tests of the guest script and of each outcome with fake VM states, SSH, serial and clock; run by hand on FreeBSD and Linux guests on bhyve |
| TPM (swtpm) | supervisor argument, exit-reason and control-channel tests; controller create, start, reset and destroy tests; real swtpm state, PCR and kill tests when swtpm is installed |
| Guest package proxy | configuration validation, Linux guest script and FreeBSD hook settings, and doctor proxy probe tests |
| i386 guests on bhyve (bhyveload instead of firmware, TPM and GDB refusal, `hw.splitlock_force` check) | controller, golden lifecycle and supervisor loader tests; booted, panicked and analyzed by hand on FreeBSD (no vmlab acceptance yet) |
| Emulated guests (FreeBSD/arm64, and amd64 with `--hypervisor qemu`) | architecture matching, `--hypervisor` selection and its refusals (bhyve for arm64, unknown names), administrator opt-in and feature refusal tests, golden emulated amd64 lifecycle with 9P; `run test`'s longer waits for emulated VMs; `emulated_9p` validation, its QEMU arguments and the `emulation:9p` check for a QEMU without the FreeBSD fix; native `make test-arm64` and `make test-amd64-emulated` (boot, console login, 9P read, write and chmod through QEMU's server) on FreeBSD, without root, and `sudo env VMLAB_EMULATED_9P=passthrough make test-amd64-emulated` (also guest owners and a symlink on the host files) with a QEMU that has the fix |
| Per-vCPU counters | libvmmapi native build, JSON precision and invalid-input tests; QMP `query-stats` mapping; live sampling in test-lab |
| File storage, isolation, allocation and confined cleanup | real file copies plus injected md/mount/extraction failures |
| Hardening with file storage | pinned imports, orphan preservation, root aliases, external-root permission repair, mountpoint symlinks and exact retry selection |
| Collection snapshot/copy/extract/verify/clear ordering | injected failures at each stage, retry evidence preservation |
| FreeBSD dumps without savecore | kerneldump extract/verify/clear and corrupt-dump tests, fuzz seeds |
| Guest-memory dumps and flattened kdump reassembly | collection and flatdump tests |
| Analysis, module/debug snapshots, kgdb and crash scripts | controller hash, allowlist, ordering and conclusiveness tests |
| Protocol framing, optional values and version rejection | protocol and socket tests, fuzz seeds |
| Atomic durable storage, v1 reading and unknown-version rejection | concurrent replacement, upgrade and failure tests |
| Installation, custom prefix and config preservation; `make install-skill` linking to the installed skill | repeated staged install test |

## Interface contracts

See [Go implementation contracts](02-architecture.md#12-go-implementation-contracts).

## Native file-storage acceptance

`sudo make test-storage` runs an explicit FreeBSD/root-only test using newly
created raw files, md devices, GPT, and a small UFS filesystem. It needs no
bootable image, kernel build, SSH key, ZFS pool, or running VM. It tests real
import, copying, offline kernel/config preparation, remounting, detach, and
storage cleanup. Set `TMPDIR` to an existing UFS directory to choose the backing
filesystem. Failures retain the printed `vmlab-storage-native-*` evidence directory;
reconcile any reported mount/device cleanup failure before removing that evidence.
There is no Linux loop-device variant yet.

The test is excluded from ordinary `make test` and `make ci`. Compile it without
running privileged operations with:

```sh
go test -tags=lab ./internal/controller -run '^$'
```

## QEMU smoke test

`make test-qemu-smoke` boots a real Linux kernel under KVM through the
controller, console broker and supervisor on a Linux host. It needs read access
to a `bzImage` and `/dev/kvm`, but not root: iproute2 is faked and the tap
netdev is replaced with QEMU user networking. The guest has an empty disk, so
the kernel panics for lack of a root filesystem; the test checks the panic on
serial, collects guest memory over QMP, verifies the kdump core and destroys
the VM.

```sh
VMLAB_QEMU_KERNEL=/boot/vmlinuz-$(uname -r) make test-qemu-smoke
```

It skips when the variable is unset or `/dev/kvm` is not accessible, and is
excluded from `make test` and `make ci`.

`make test-qemu-freebsd` runs a FreeBSD guest on QEMU the same way, without
root. QEMU user networking on the lab subnet replaces the tap and forwards a
local port to the guest's SSH. It verifies:

- seed provisioning;
- the marked provisioning reboot that installs the payload kernel, which the
  supervisor continues by restarting QEMU while the console log carries on;
- a second start that needs no reboot;
- a panic whose unmarked reboot ends the VM;
- collection of `vmcore.N` and `info.N` with the built-in reader.

The template must contain the vmlab rc.d hook (`guest/freebsd/README.md`).
The kernel is a directory with `kernel` and `kernel.debug`.
`VMLAB_QEMU_KEEP_CORE=PATH` keeps the core, for example to check it with
`kgdb` on a FreeBSD host.

```sh
VMLAB_QEMU_FREEBSD_IMAGE=/path/freebsd-seed.raw \
VMLAB_QEMU_FREEBSD_KERNEL=/path/generic make test-qemu-freebsd
```

## Native acceptance

**Host:** a dedicated FreeBSD/amd64 (bhyve) or Linux/amd64 (QEMU/KVM) host
with no other VMs or controllers. Tap and nmdm numbers are global, so separate
durable roots do not keep two controllers apart. You need root access and the
host's hypervisor facilities and firmware (see the
[user guide](03-user-guide.md#2-host-prerequisites)).

**Storage:** a new ZFS dataset ending in `/vmlab-test` with no acceptance
resources in it, or a new directory for file storage (below). The test runs
`host init --confirm` to create that namespace before doctor runs. It can only
create the root the daemon is configured with.

**Network:** a private `bridge98` on `192.0.3.0/24` with no other users.

**Also:** the guest's analyzer (kgdb or crash) when testing panics, a guest
image with matching kernel, debug files and modules, and a dedicated SSH key
pair. Only the public key enters the daemon configuration (`ssh_authorized_keys`). No passthrough is
used.

`VMLAB_TEST_GUEST_OS` selects the guest: `freebsd` (the default) needs a
GPT/UFS FreeBSD raw image (seed-ready on Linux hosts) and a FreeBSD kernel
build; `linux` needs a cloud-init Linux raw image, a Linux kernel build tree or
bundle, and `VMLAB_TEST_ROOT_DEVICE` (for example `/dev/vda1`). Set the
following variables explicitly:

```sh
sudo env VMLAB_ENABLE=1 \
  VMLAB_TEST_ZFS_ROOT=tank/vmlab-test \
  VMLAB_TEST_IMAGE=/approved/base.raw \
  VMLAB_TEST_KERNEL=/approved/matching-kernel \
  VMLAB_TEST_IDENTITY=/path/to/private-key \
  VMLAB_TEST_PUBLIC_KEY=/path/to/private-key.pub \
  make test-lab
```

For a host without ZFS, replace the ZFS-root variable with the file backend and
a new absolute directory. The directory must not already exist:

```sh
sudo env VMLAB_ENABLE=1 \
  VMLAB_TEST_GUEST_OS=linux \
  VMLAB_TEST_ROOT_DEVICE=/dev/vda1 \
  VMLAB_TEST_STORAGE_BACKEND=file \
  VMLAB_TEST_STORAGE_ROOT=/var/tmp/vmlab-test \
  VMLAB_TEST_IMAGE=/approved/cloud.raw \
  VMLAB_TEST_KERNEL=/approved/linux-build \
  VMLAB_TEST_IDENTITY=/path/to/private-key \
  VMLAB_TEST_PUBLIC_KEY=/path/to/private-key.pub \
  make test-lab
```

Every host, guest and backend combination checks the same behavior. The test
runs a staged daemon and helper set, or the installed binaries when
`VMLAB_TEST_INSTALLED=1`. It initializes its namespace and requires doctor to
pass. It then checks boot, live counters, SSH/SCP, 9P, a data disk, serial forwarding,
reset, persistence, stop/start and cleanup.

On failure, the VM and all evidence stay for inspection. Do not rerun the test
or delete the evidence automatically. Logs and artifacts stay in the printed
`/tmp/vmlab-native-*` directory, along with the fixture kernel registration.

Ordinary acceptance never panics a guest. Add `VMLAB_PANIC=1` to opt in to an
intentional guest panic, a completed dump, collection and analysis. A FreeBSD
guest is set up to dump automatically instead of entering DDB. A Linux guest is
crashed with `sysrq-trigger` and collected with the VM's default dump method
(`guest-memory` on QEMU, `kdump` on bhyve). With file storage, a completed
collection from a dump disk also keeps a full raw dump copy in the returned
artifact directory.

## Verification status

**Linux/QEMU-KVM**, checked on 2026-11-25 on Debian 13 (kernel 7.2, AMD
Ryzen AI MAX+ 395) with QEMU 10.0.13, OVMF 2025.02, swtpm 0.7.1, squid 6.13,
crash 8.0.6 and file storage on ext4:

- `make ci`, `make test-qemu-smoke` and `make test-qemu-freebsd`;
- native acceptance (`make test-lab`, with the panic opt-in) for a Debian 13
  guest and a FreeBSD 15.1 guest: boot, counters, SSH/SCP, 9P, console,
  reset, stop/start, dump collection, and crash analysis of the Linux core;
- tap and bridge networking under systemd and NetworkManager: one tap per VM,
  taps made by other tools left alone, nothing left after `vm destroy`;
- the FreeBSD seed hook: the provisioning reboot, a second start with no
  reboot, a panic dump to the dump disk, and `vmcore.N` from the built-in
  reader;
- Linux guests with `guest-memory` and with `kdump` (kdump-tools);
- the systemd unit: guests, consoles and swtpm survive `systemctl restart
  vmlabd`, and VMs from an earlier build are recognized through `/proc`
  after their helpers are replaced;
- stop reasons: `poweroff`, `forced`, `reboot`, `signal`, `tpm-exited`;
- swtpm TPMs for Linux and FreeBSD guests: state and PCR persistence,
  `vm tpm reset`, a killed swtpm, and collection from a TPM guest;
- the squid package proxy for apt and pkg, the domain allowlist, caching with
  `guest_proxy_apt_http`, and removal when `guest_proxy` is unset;
- `vm list`, `vm wait`, identity order and `--ssh-option` limits;
- FreeBSD/arm64 under emulation: seed provisioning, a panic and its dump;
- the permission checks: the lab group can reach the control and console
  sockets but not QMP, serial or swtpm sockets;
- on 2026-11-26, kernels, builds and generations: migration of four symbol
  sets, `vm build` on a Debian build tree (unchanged, half finished, a new
  release), out-of-tree modules added and dropped, pruning, pinning,
  `--generation`, and collecting and analyzing a generation's panic;
- module trees written into the ext4 root before boot (e2fsprogs 1.47.2): a
  generation with a new release boots, which it didn't when the seed script
  installed the modules; after a panic, `e2fsck` replays the journal and the
  next generation boots; `depmod` indexes an out-of-tree module, which
  loads; `vm start --repair`.

Not verified on Linux: ZFS storage, PCI passthrough, Fedora or Ubuntu guests,
and kgdb analysis (the dump is left for offline analysis).

**swtpm** has been tested at 0.10 on FreeBSD and 0.7.1 on Debian 13.

**FreeBSD/bhyve**: commits up to 722d0b4 (2026-11-25, which added `vm wait`)
were tested there live, including a Debian guest. Later changes to the Linux
guest script (module installation and SSH setup at every boot, and
reinstalling a rebuild that keeps its release) have run only on QEMU or in
script tests. Check Linux guests on bhyve again before relying on them.
Writing module trees with e2fsprogs on a FreeBSD host is untested.
