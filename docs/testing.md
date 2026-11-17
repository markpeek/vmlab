# Testing and native acceptance

Use local checks for build and regression verification. Native acceptance
exercises real VMs on a dedicated, prepared FreeBSD host.

## Capability checklist

All application capabilities below are implemented. Unit, fake-host and
unprivileged subprocess tests run in `make ci`. Real hypervisor acceptance is a
separate gate; implementation does not imply that native acceptance has passed.

| Capability | Automated coverage |
|---|---|
| Host doctor and default/config validation | configuration, controller and CLI/daemon tests |
| Template import/list/removal and confirmations | controller resource and subprocess tests |
| Symbol registration/listing, hashing and symlink handling | controller and subprocess tests |
| VM creation, allocation and rollback | controller exact-resource and injected-failure tests |
| Start/status/stop/reset/destroy and run lifecycle | controller dry-run, restart/PID and subprocess tests |
| Guest kernel/network/dump/SSH preparation | confined mounted-directory tests |
| Serial capture, single writer, slow reader detachment | console broker tests |
| Console raw mode, restoration and Ctrl-] | real FreeBSD PTY detach, EOF and cancellation tests |
| Supervisor restrictions, signals and durable exit | supervisor and real bhyve-help subprocess tests |
| SSH/SCP client and private-key boundary | argument construction; native transfers in test-lab |
| Optional 9P and loopback GDB | controller arguments and share lifecycle tests |
| Per-vCPU libvmmapi counters | native build, JSON precision and invalid-input tests; live sampling in test-lab |
| File storage on UFS, isolation, allocation and confined cleanup | real file copies plus injected md/mount/extraction failures |
| Hardening with file storage | pinned imports, orphan preservation, root aliases, external-root permission repair, mountpoint symlinks and exact retry selection |
| Collection snapshot/copy/extract/verify/clear ordering | injected failures at each stage, retry evidence preservation |
| Analysis, module/debug snapshots and kgdb script | controller hash, allowlist and ordering tests |
| Protocol framing, optional values and version rejection | protocol and socket tests, fuzz seeds |
| Atomic durable storage and legacy rejection | concurrent replacement and failure tests |
| Installation, custom prefix and config preservation | repeated staged install test |

## Interface contracts

- Socket requests/responses require `version: 1`.
- Durable JSON objects require `schema_version: 1`. The argv record is an object
  with an `args` array. Missing/unsupported schemas are rejected without rewrite.
- Default state/runtime/ZFS roots use `bhyve-lab-go`.
- `helper_root` supports a staged installation and defaults to `/usr/local/libexec`.
- Omitted artifact roots are derived from the configured state root.
- Guest filesystem writes are confined with `os.Root`. Slow console clients are
  detached rather than allowed to stall serial evidence capture.
- CLI response failures exit 2, local errors exit 1, and SSH/SCP propagate their
  child exit codes. Supervisor setup failures exit 125.

## Native file-storage acceptance

`sudo make test-storage` runs an explicit FreeBSD/root-only test using newly
created raw files, md devices, GPT, and a small UFS filesystem. It needs no
bootable image, kernel build, SSH key, ZFS pool, or running VM. It tests real
import, copying, offline kernel/config preparation, remounting, detach, and
storage cleanup. Set `TMPDIR` to an existing UFS directory to choose the backing
filesystem. Failures retain the printed `blg-storage-native-*` evidence directory;
reconcile any reported mount/device cleanup failure before removing that evidence.

The test is excluded from ordinary `make test` and `make ci`. Compile it without
running privileged operations with:

```sh
go test -tags=lab ./internal/controller -run '^$'
```

## Native acceptance

Use a dedicated FreeBSD/amd64 host with no existing VMs or independent controller.
Separate durable roots alone do not coordinate global tap/nmdm allocation.
Configure a dedicated dataset ending in `/bhyve-lab-go-test` with no existing
acceptance resources, or select file storage using a new directory as below.
The test uses `host init --confirm` to create that namespace
before doctor runs. This operation can only create the daemon-configured root.
Use a private `bridge98` network at `192.0.3.0/24` without other users.

Prerequisites: root access, vmm/nmdm/bridge/tuntap facilities, firmware, kgdb,
a GPT/UFS FreeBSD raw image, matching kernel/kernel.debug files and modules,
and a dedicated SSH key pair. Only the public key enters daemon configuration.
No passthrough is used. Set the following variables explicitly:

```sh
sudo env BHYVE_LAB_ENABLE=1 \
  BHYVE_LAB_TEST_ZFS_ROOT=tank/bhyve-lab-go-test \
  BHYVE_LAB_TEST_IMAGE=/approved/base.raw \
  BHYVE_LAB_TEST_SYMBOLS=/approved/matching-kernel \
  BHYVE_LAB_TEST_IDENTITY=/path/to/private-key \
  BHYVE_LAB_TEST_PUBLIC_KEY=/path/to/private-key.pub \
  make test-lab
```

For a UFS-only host, replace the ZFS-root variable with the file backend and a
new absolute directory on UFS. The directory must not already exist:

```sh
sudo env BHYVE_LAB_ENABLE=1 \
  BHYVE_LAB_TEST_STORAGE_BACKEND=file \
  BHYVE_LAB_TEST_STORAGE_ROOT=/var/tmp/bhyve-lab-go-test \
  BHYVE_LAB_TEST_IMAGE=/approved/base.raw \
  BHYVE_LAB_TEST_SYMBOLS=/approved/matching-kernel \
  BHYVE_LAB_TEST_IDENTITY=/path/to/private-key \
  BHYVE_LAB_TEST_PUBLIC_KEY=/path/to/private-key.pub \
  make test-lab
```

Both backend runs exercise the same boot, transfer, reset, persistence, and
cleanup behavior. Add the panic opt-in below to verify real dump collection and
kgdb for each backend. A completed file-backend collection also retains a full
raw dump copy in the returned artifact directory.

The test runs a staged daemon/helper set (or installed binaries when
`BHYVE_LAB_TEST_INSTALLED=1`), initializes its configured namespace, requires
doctor to pass, and verifies boot, live counters, SSH/SCP, 9P, serial forwarding,
reset, stop/start and cleanup.
Failures retain the VM and all evidence for inspection; do not automatically
rerun or delete evidence. Logs and artifacts remain in the printed `/tmp/blg-native-*`
directory. The fixture symbol registration remains there for inspection.

Add `BHYVE_LAB_PANIC=1` only to explicitly select an intentional guest panic,
completed dump, collection and kgdb analysis. Ordinary acceptance never panics a
guest. The panic case configures automatic dumping, rather than entering DDB.
The raw-terminal detach/restoration paths are also covered by ordinary tests
using real FreeBSD PTYs; an operator may additionally inspect the live console.

## Local checks

Run `make test` for unit and unprivileged subprocess tests. Run `make ci`
for formatting, module tidiness and checksum verification, vet, lint, race
and coverage tests, vulnerability checks, and production builds. The complete
checks require FreeBSD/amd64 and the development tools listed in the
[README](../README.md#build-and-development).

`make ci` does not install services or start VMs. Native acceptance is a
separate, explicit `make test-lab` invocation with the prerequisites above.
No hosted CI or deployment is performed by these local checks.
