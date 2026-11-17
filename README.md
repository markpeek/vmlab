# bhyve Lab for Go

A local controller for disposable FreeBSD kernel debugging VMs. The root daemon
owns bhyve, file or ZFS storage, host-only networking, serial capture, and crash artifacts. An
unprivileged client uses versioned JSON over a group-restricted Unix socket.

See the [architecture](docs/02-architecture.md), [user guide](docs/03-user-guide.md),
and [testing guide](docs/testing.md) for setup, operation, and verification.

## Build and development

Production target: FreeBSD/amd64, Go **1.27.3**, a C compiler, FreeBSD headers,
and `libvmmapi` (from the base system). Native statistics require cgo.
Development additionally requires **golangci-lint 2.15.0**. `goimports` and
`govulncheck` are pinned in `tools/go.mod` and run through `go tool`; separate
installation is unnecessary. The first invocation downloads module dependencies.

```sh
make                  # four binaries under bin/
make fmt              # apply gofmt and goimports
make test             # unit and unprivileged subprocess tests
make ci               # complete verification, coverage and production builds
```

`make ci` checks formatting, module tidiness/checksums, vet, lint, race tests,
coverage, vulnerabilities, and all four builds. It does not modify source,
install services, or start VMs. Vulnerability scanning needs network access.
Reports are written to `coverage/coverage.out` and `coverage/coverage.html`.
The race-test wrapper disables ASLR only for each test process using FreeBSD
[`proccontrol`](https://man.freebsd.org/cgi/man.cgi?query=proccontrol&sektion=1),
and checks that the Go test completion marker was emitted. This handles native
C sanitizer startup failures without changing host settings.

Focused commands:

```sh
go vet ./...
golangci-lint run
go test -race -exec "$(pwd)/scripts/test-exec.sh" ./...
go -C tools tool goimports -l ../cmd ../internal ../tests
go -C tools tool govulncheck -C .. ./...
go test ./internal/protocol -run '^$' -fuzz FuzzDecode -fuzztime 10s
go test ./internal/controller -run '^$' -fuzz FuzzGuestPartition -fuzztime 10s
```

`make clean` removes binaries and coverage reports. No hosted CI is configured.

## Install and configure

```sh
sudo pw groupadd bhyvelab                       # if not already present
sudo pw groupmod bhyvelab -m USER
sudo make install
```

Log in again after group changes. Installation supports `PREFIX` and `DESTDIR`,
installs a `.toml.example`, and preserves an existing `bhyve-lab.toml`.
`helper_root` must point to the installed helpers; custom prefixes are substituted
in the installed sample and rc script.

Give each controller its own state and storage roots. Do not run independent
controllers on the same bridge or tap/nmdm allocation range.

Load `vmm`, `nmdm`, and
`if_bridge`, and review `/usr/local/etc/bhyve-lab.toml`. FreeBSD GENERIC includes
tuntap; a modular custom kernel needs `if_tuntap`, not the obsolete `if_tap`.
The default state and runtime roots are `/var/db/bhyve-lab-go` and
`/var/run/bhyve-lab-go`; the default ZFS root is `zroot/bhyve-lab-go`.

For a UFS host without a ZFS pool, set the following in
`/usr/local/etc/bhyve-lab.toml` before starting the daemon:

```toml
storage_backend = "file"
storage_root = "/var/db/bhyve-lab-go/storage"
```

The default backend remains `zfs` for existing installations. File storage uses
full private raw-image copies, temporarily attaches them with `mdconfig` for
guest preparation and dump extraction, and needs no additional disk device.
Budget one template plus one system disk and dump disk per VM, plus a full dump
copy for each collection. Existing ZFS resources are not migrated or reinterpreted
when changing the backend; use separate state roots for separate inventories.

```sh
sudo sysrc kld_list+="vmm nmdm if_bridge"
sudo sysrc bhyve_labd_enable=YES
sudo service bhyve_labd start
bhyve-lab host init --confirm
bhyve-lab --json host doctor
make install-skill CODEX_SKILLS_DIR=/home/USER/.codex/skills
```

Only trusted lab users should belong to `bhyvelab`: they can run test kernels and
destroy disposable lab resources. The private key stays with the unprivileged
client; configure only its matching public-key path in `ssh_authorized_key`.

## Use

```sh
bhyve-lab template import freebsd-base /approved/base.raw
bhyve-lab symbols register driver-debug /approved/kernel-build --kind host-build
bhyve-lab run start repro-1 --template freebsd-base --symbols driver-debug
bhyve-lab vm ssh repro-1 -i /path/to/private-key -- uname -a
bhyve-lab vm push repro-1 ./driver.ko /tmp/driver.ko -i /path/to/private-key
bhyve-lab vm logs repro-1 --lines 200
bhyve-lab vm console repro-1
```

Ctrl-] detaches from the console; logging continues. SSH/SCP helpers disable
persistent host-key checks for isolated disposable guests and must only be used
on the private lab network. `vm stats` reads per-vCPU libvmmapi counters.

After a completed dump and stopped VM, use `run collect`, then `run analyze`
with optional `--module /approved/driver.ko`. Collection retains a snapshot or raw copy,
verifies nonempty core and info files, and clears the live dump header only after
verification. Analysis uses the recorded symbol manifest and snapshots module
and sibling `.ko.debug` files into its artifacts.

The [driver example](examples/device-driver/README.md) keeps deployment,
watching and recovery separate. Its `demo` command explicitly triggers a panic.

## Native acceptance

`make test-lab` is explicitly enabled and uses a dedicated prepared FreeBSD host,
storage root and private network. See
[acceptance prerequisites](docs/testing.md#native-acceptance).
It is never part of `make ci`. Panic testing requires an additional opt-in.
`sudo make test-storage` separately tests real file-backed GEOM/UFS preparation
without needing a bootable guest image or starting bhyve; it requires root and
uses only newly created temporary files and md devices.

The supported boundary is amd64 UEFI guests with GPT/UFS disks, file copies or ZFS clones,
host-only networking, nmdm capture, dedicated dump disks and kgdb. MCP, NAT, DHCP,
installer orchestration, checkpoints and ZFS-root guests are outside the
supported scope.
