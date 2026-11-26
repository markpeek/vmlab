# vmlab

A local controller for disposable kernel debugging VMs. It runs FreeBSD and
Linux guests on a FreeBSD/bhyve host or a Linux/QEMU-KVM host. The root daemon
owns the hypervisor, file or ZFS storage, host-only networking, serial capture,
and crash artifacts. An unprivileged client uses versioned JSON over a
group-restricted Unix socket.

See the [architecture](docs/02-architecture.md), [user guide](docs/03-user-guide.md),
and [testing guide](docs/testing.md) for setup, operation, and verification, and
the [security model](SECURITY.md) for trust boundaries and known gaps.

## Build and development

Production targets:

- FreeBSD/amd64 with bhyve. Native statistics use cgo and `libvmmapi` (from
  the base system), so builds need a C compiler and FreeBSD headers.
- Linux/amd64 with QEMU 7.2 or later and KVM, OVMF firmware, iproute2 and
  util-linux (`losetup`, `findmnt`, `mount`). `zfsutils` is needed only for
  ZFS storage and `crash` only for Linux guest analysis.

Both need Go **1.27.3**. Development additionally requires a C compiler for
race tests and **golangci-lint 2.15.0**. `goimports` and `govulncheck` are
pinned in `tools/go.mod` and run through `go tool`; separate installation is
unnecessary. The first invocation downloads module dependencies.

```sh
make                  # four binaries under bin/
make fmt              # apply gofmt and goimports
make test             # unit and unprivileged subprocess tests
make ci               # complete verification, coverage and production builds
```

`make ci` runs on FreeBSD/amd64 or Linux/amd64. It checks formatting, module
tidiness/checksums, vet, lint, race tests, coverage, vulnerabilities, and all
four builds, and also vets and builds the other production OS. It does not
modify source, install services, or start VMs. Vulnerability scanning needs
network access. Reports are written to `coverage/coverage.out` and
`coverage/coverage.html`. On FreeBSD the race-test wrapper disables ASLR only
for each test process using
[`proccontrol`](https://man.freebsd.org/cgi/man.cgi?query=proccontrol&sektion=1);
on both systems it checks that the Go test completion marker was emitted. This
handles native C sanitizer startup failures without changing host settings.

Focused commands:

```sh
go vet ./...
GOOS=freebsd CGO_ENABLED=0 go vet ./...     # or GOOS=linux on FreeBSD
golangci-lint run
go test -race -exec "$(pwd)/scripts/test-exec.sh" ./...
go -C tools tool goimports -l ../cmd ../internal ../tests
go -C tools tool govulncheck -C .. ./...
go test ./internal/protocol -run '^$' -fuzz FuzzDecode -fuzztime 10s
go test ./internal/controller -run '^$' -fuzz FuzzGuestPartition -fuzztime 10s
go test ./internal/kerneldump -run '^$' -fuzz FuzzLocate -fuzztime 10s
```

`make clean` removes binaries and coverage reports. No hosted CI is configured.

## Install and configure

On FreeBSD:

```sh
sudo pw groupadd vmlab                       # if not already present
sudo pw groupmod vmlab -m USER
make
sudo make install
```

On Linux:

```sh
sudo groupadd vmlab                          # if not already present
sudo usermod -aG vmlab USER
make
sudo make install
```

Log in again after group changes. Installation supports `PREFIX` and `DESTDIR`,
installs a `.toml.example`, and preserves an existing `vmlab.toml`. It installs
the rc script on FreeBSD and a systemd unit in `PREFIX/lib/systemd/system` on
Linux, plus the guest template hooks in `PREFIX/share/vmlab/guest`.
`helper_root` must point to the installed helpers; custom prefixes are
substituted in the installed sample, rc script and unit.

Give each controller its own state and storage roots. Do not run independent
controllers on the same bridge or tap/nmdm allocation range.

`hypervisor` defaults to `bhyve` on FreeBSD and `qemu` on Linux; firmware and
analyzer paths follow it. Review `/usr/local/etc/vmlab.toml`. The default
state and runtime roots are `/var/db/vmlab` and `/var/run/vmlab`; the default
ZFS root is `zroot/vmlab`.

On FreeBSD, load `vmm`, `nmdm`, and `if_bridge`. FreeBSD GENERIC includes
tuntap; a modular custom kernel needs `if_tuntap`, not the obsolete `if_tap`.
On Linux, the host needs `/dev/kvm`, `/dev/net/tun` and the bridge module
(loaded on demand); OVMF defaults to `/usr/share/OVMF/OVMF_CODE_4M.fd` with
per-VM variables copied from `OVMF_VARS_4M.fd`.

For a host without a ZFS pool (UFS, ext4, xfs), set the following in
`/usr/local/etc/vmlab.toml` before starting the daemon:

```toml
storage_backend = "file"
storage_root = "/var/db/vmlab/storage"
```

The default backend remains `zfs` for existing installations. File storage uses
full private raw-image copies, temporarily attaches them with `mdconfig`
(FreeBSD) or `losetup` (Linux) for guest preparation and dump extraction, and
needs no additional disk device. Budget one template plus one system disk and
dump disk per VM, plus a full dump copy for each collection. Existing ZFS
resources are not migrated or reinterpreted when changing the backend; use
separate state roots for separate inventories.

On FreeBSD:

```sh
sudo sysrc kld_list+="vmm nmdm if_bridge"
sudo sysrc vmlabd_enable=YES
sudo service vmlabd start
```

On Linux:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now vmlabd
```

Then, on either host:

```sh
vmlab host init --confirm
vmlab --json host doctor
make install-skill SKILLS_DIR=$HOME/.claude/skills   # or ~/.codex/skills
```

Only trusted lab users should belong to `vmlab`: they can run test kernels and
destroy disposable lab resources. The private key stays with the unprivileged
client; configure only its matching public-key path in `ssh_authorized_key`.

## Use

```sh
vmlab template import freebsd-base /approved/base.raw
vmlab symbols register driver-debug /approved/kernel-build --kind host-build
vmlab run start repro-1 --template freebsd-base --symbols driver-debug
export VMLAB_IDENTITY=/path/to/private-key
vmlab vm wait repro-1 --ssh
vmlab vm ssh repro-1 -- uname -a
vmlab vm push repro-1 ./driver.ko /tmp/driver.ko -i /path/to/private-key
vmlab vm logs repro-1 --lines 200
vmlab vm console repro-1
```

Linux guests use a cloud-init image and a kernel build tree:

```sh
vmlab template import debian /approved/debian-generic.raw \
  --guest-os linux --root-device /dev/vda1
vmlab symbols register linux-debug /approved/linux --guest-os linux --kind host-build
vmlab run start repro-2 --template debian --symbols linux-debug
```

Ctrl-] detaches from the console; logging continues. SSH/SCP helpers disable
persistent host-key checks for isolated disposable guests and must only be used
on the private lab network. `vm stats` reads per-vCPU counters: libvmmapi on
bhyve, QMP `query-stats` on QEMU.

After a crash, use `run collect`, then `run analyze` with optional
`--module /approved/driver.ko`. Collection follows the VM's dump method: a
FreeBSD dump disk (snapshot or raw copy, extract, verify, then clear the dump
header), a QEMU guest-memory dump of a panicked Linux guest, or a Linux kdump
vmcore copied from the dump disk. Analysis uses the recorded symbol manifest,
runs kgdb (FreeBSD guests) or crash (Linux guests), and snapshots modules into
its artifacts. If the analyzer is not installed, the collected run is left
ready for offline analysis.

The [driver example](examples/device-driver/README.md) keeps deployment,
watching and recovery separate. Its `demo` command explicitly triggers a panic.
Template requirements for seed provisioning are in
[guest/freebsd](guest/freebsd/README.md) and [guest/linux](guest/linux/README.md).

## Native acceptance

`make test-lab` is explicitly enabled and uses a dedicated prepared FreeBSD or
Linux host, storage root and private network, with a FreeBSD or Linux guest.
See [acceptance prerequisites](docs/testing.md#native-acceptance).
It is never part of `make ci`. Panic testing requires an additional opt-in.
`sudo make test-storage` separately tests real file-backed GEOM/UFS preparation
on FreeBSD without needing a bootable guest image or starting bhyve; it requires
root and uses only newly created temporary files and md devices.
`make test-qemu-smoke` boots a real Linux kernel under KVM without root and
collects its memory after a panic.

The supported boundary is amd64 UEFI guests: FreeBSD with GPT/UFS disks and
Linux cloud-init images, on file copies or ZFS clones, with host-only
networking, brokered serial capture, dedicated dump disks, and kgdb or crash.
MCP, NAT, DHCP, installer orchestration, checkpoints and ZFS-root guests are
outside the supported scope.
