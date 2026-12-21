# vmlab

vmlab runs disposable virtual machines for kernel and device-driver
development, and is built to be driven by automation and AI coding agents.
An agent can boot a test kernel, panic it, collect the crash dump and run
kgdb or crash on it, without root and without being able to touch anything
on the host outside the lab.

It runs FreeBSD and Linux guests, on a FreeBSD host with bhyve or a Linux
host with QEMU/KVM.

- **Fast kernel iteration:** rebuild, run `vmlab vm build`, restart. The VM
  boots the new kernel in under a minute; you don't need a new VM per build.
- **Crash capture:** each VM has its own dump disk. `run collect` saves the
  dump with the exact kernel that crashed, and `run analyze` opens it in
  kgdb (FreeBSD) or crash (Linux).
- **Contained:** a root daemon owns the hypervisor, storage and a host-only
  network. Users and agents talk to it over a Unix socket, limited to the
  `vmlab` group, and can only act on lab VMs.
- **Scriptable:** every command takes `--json`. A [skill](skills/vmlab/SKILL.md)
  teaches Claude Code and Codex how to use it.

Also available: serial console capture, SSH into guests, GDB stubs, TPM 2.0
(swtpm), 9P shares, PCI passthrough, FreeBSD/i386 guests on bhyve, and
FreeBSD/arm64 guests, or amd64 guests with `--hypervisor qemu`, under emulation
(experimental).

## Getting started on FreeBSD

You need an amd64 machine with hardware virtualization, FreeBSD 15, and
Go 1.27.3. A ZFS pool is the default for VM storage; without one, use file
storage (step 4).

**1. Install packages.** `edk2-bhyve` is the guest firmware, and `gdb`
provides kgdb. `swtpm` is only needed for VMs with a TPM.

```sh
sudo pkg install edk2-bhyve gdb swtpm
```

**2. Create the group and add yourself.** Then log out and back in, and check
that `id -Gn` lists `vmlab`.

```sh
sudo pw groupadd vmlab
sudo pw groupmod vmlab -m $USER
```

**3. Build and install.**

```sh
make
sudo make install
sudo install -d -o root -g vmlab -m 2770 /var/tmp/vmlab-imports
```

This installs the binaries, the rc script and `/usr/local/etc/vmlab.toml`.
`/var/tmp/vmlab-imports` is where you put disk images to import.

**4. Configure.** Create an SSH key for the lab VMs and tell the client to
use it. `vm create` puts its `.pub` file in each guest you create:

```sh
ssh-keygen -t ed25519 -f ~/.ssh/vmlab -N ''
mkdir -p ~/.config/vmlab
echo 'identity = "~/.ssh/vmlab"' > ~/.config/vmlab/client.toml
```

Without a ZFS pool, edit `/usr/local/etc/vmlab.toml`:

```toml
storage_backend = "file"
```

The defaults use the `zroot/vmlab` dataset, bridge `bridge99` and the
`10.231.0.0/24` network. vmlab creates the bridge and taps itself.

**5. Start the daemon.**

```sh
sudo sysrc kld_list+="vmm nmdm if_bridge"
sudo kldload -n vmm nmdm if_bridge
sudo sysrc vmlabd_enable=YES
sudo service vmlabd start
vmlab host init --confirm
vmlab host doctor
```

Every `host doctor` check should pass. A missing analyzer is reported but
isn't a failure, and `ssh-authorized-keys` warns until the host has keys of
its own (section 4.1 of the user guide); your client's key is enough.

**6. Boot a VM.** Download a FreeBSD amd64 UFS raw image (for example
`FreeBSD-15.1-RELEASE-amd64-ufs.raw` from download.freebsd.org), unpack it
into `/var/tmp/vmlab-imports`, and build a kernel if you haven't:

```sh
make -C /usr/src -j$(sysctl -n hw.ncpu) buildkernel KERNCONF=GENERIC
```

Then:

```sh
vmlab template import freebsd-15 /var/tmp/vmlab-imports/FreeBSD-15.1-RELEASE-amd64-ufs.raw
vmlab vm create dev --template freebsd-15 --disposable \
    --build /usr/obj/usr/src/amd64.amd64/sys/GENERIC
vmlab vm start dev
vmlab vm wait dev --ssh
vmlab vm ssh dev -- uname -a
```

`--build` points the VM at your kernel build tree. Continue with
[Working with vmlab](#working-with-vmlab).

## Getting started on Linux

You need an amd64 machine with KVM, and Go 1.27.3 (from go.dev; distribution
packages are usually older). These steps use Debian 13, which is what
vmlab is tested on.

**1. Install packages.** `crash` analyzes Linux guest dumps. `swtpm` is only
needed for VMs with a TPM, and `zfsutils-linux` only for ZFS storage.

```sh
sudo apt install gcc make qemu-system-x86 ovmf iproute2 util-linux crash swtpm
```

**2. Create the group and add yourself.** Then log out and back in, and check
that `id -Gn` lists `vmlab`.

```sh
sudo groupadd vmlab
sudo usermod -aG vmlab $USER
```

**3. Build and install.**

```sh
make
sudo make install
sudo install -d -o root -g vmlab -m 2770 /var/tmp/vmlab-imports
```

This installs the binaries, a systemd unit and `/usr/local/etc/vmlab.toml`.
`/var/tmp/vmlab-imports` is where you put disk images to import.

**4. Configure.** Create an SSH key for the lab VMs and tell the client to
use it. `vm create` puts its `.pub` file in each guest you create:

```sh
ssh-keygen -t ed25519 -f ~/.ssh/vmlab -N ''
mkdir -p ~/.config/vmlab
echo 'identity = "~/.ssh/vmlab"' > ~/.config/vmlab/client.toml
```

Then edit `/usr/local/etc/vmlab.toml`. Most Linux hosts have no ZFS pool,
so use file storage:

```toml
storage_backend = "file"
```

The defaults use bridge `bridge99` and the `10.231.0.0/24` network. vmlab
creates the bridge and taps itself; keep NetworkManager or
systemd-networkd from managing them.

**5. Start the daemon.**

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now vmlabd
vmlab host init --confirm
vmlab host doctor
```

Every `host doctor` check should pass. A missing analyzer is reported but
isn't a failure, and `ssh-authorized-keys` warns until the host has keys of
its own (section 4.1 of the user guide); your client's key is enough.

**6. Boot a VM.** Download a Debian "generic cloud" image
(`debian-13-generic-amd64.raw` from cloud.debian.org) into
`/var/tmp/vmlab-imports`. Build your kernel with the guest's disk drivers
built in (`CONFIG_VIRTIO_BLK=y`, `CONFIG_EXT4_FS=y`, plus `CONFIG_PVPANIC=y`
and `CONFIG_PVPANIC_MMIO=y` for panic detection), and install its modules
into the tree:

```sh
cd ~/src/linux
make -j$(nproc) bzImage modules
make modules_install INSTALL_MOD_PATH="$PWD"
```

Then:

```sh
vmlab template import debian-13 /var/tmp/vmlab-imports/debian-13-generic-amd64.raw \
    --guest-os linux --root-device /dev/vda1
vmlab vm create dev --template debian-13 --disposable --build ~/src/linux
vmlab vm start dev
vmlab vm wait dev --ssh
vmlab vm ssh dev -- uname -a
```

FreeBSD guests also run on Linux hosts, but their image needs vmlab's guest
hook first; see [guest/freebsd](guest/freebsd/README.md).

## Working with vmlab

**Iterate on a kernel.** After each rebuild:

```sh
vmlab vm build dev          # take the new build; stores only changed files
vmlab vm stop dev && vmlab vm start dev && vmlab vm wait dev --ssh
```

`vmlab vm generations dev` lists earlier builds, and
`vmlab vm start dev --generation 1` goes back to one.

**Debug a crash.** When the guest panics:

```sh
vmlab run collect dev       # save the dump with the kernel that crashed
vmlab run analyze dev       # run kgdb or crash on it
```

**Other everyday commands:**

```sh
vmlab vm list
vmlab vm push dev ./driver.ko /tmp/driver.ko
vmlab vm logs dev --lines 200      # serial console log
vmlab vm console dev               # interactive console; Ctrl-] detaches
vmlab vm stop dev && vmlab vm destroy dev
```

**Use it from an AI agent.** `make install` puts the skill under
`/usr/local/share/vmlab/skills`. Link it where your agent finds it, as the
user who runs the agent:

```sh
make install-skill SKILLS_DIR=$HOME/.claude/skills     # or ~/.codex/skills
```

The link follows upgrades, so the skill always matches the installed vmlab.

The [user guide](docs/03-user-guide.md) covers everything else: templates,
named kernels, out-of-tree modules, TPMs, arm64 and i386 guests, package access for
guests, and troubleshooting. The [driver example](examples/device-driver/README.md)
shows a complete build, load, panic and analyze loop.

## Documentation

- [User guide](docs/03-user-guide.md): setup and every task in detail.
- [Architecture](docs/02-architecture.md): how the daemon, supervisor and
  hypervisors fit together.
- [Security model](SECURITY.md): what the lab protects, and known gaps.
- [Testing](docs/testing.md): unit, golden and native acceptance tests.
- [Requirements](docs/01-product-requirements.md): scope and goals.

## Development

Building needs Go 1.27.3 and a C compiler; on FreeBSD the build links
`libvmmapi` from the base system. `make ci` also needs golangci-lint
2.15.0. `goimports` and `govulncheck` are pinned in `tools/go.mod` and run
through `go tool`.

```sh
make            # build the four binaries into bin/
make fmt        # gofmt and goimports
make test       # unit tests
make ci         # everything CI checks: format, vet, lint, race tests,
                # coverage, vulnerabilities, and builds for both OSes
```

`make ci` never installs anything or starts VMs. Its vulnerability check
needs network access, and coverage goes to `coverage/`. There is no hosted
CI; run it before committing.

Tests against real hypervisors are separate and opt-in. They need a
prepared host; see [native acceptance](docs/testing.md#native-acceptance).

```sh
make test-lab           # boots real guests on this host
sudo make test-storage  # file storage on real md devices (FreeBSD)
make test-qemu-smoke    # boots and panics a Linux kernel under KVM
make test-arm64         # boots FreeBSD/arm64 under emulation
make test-amd64-emulated  # boots amd64 under emulation and uses 9P
```

## Scope

Supported: amd64 UEFI guests (FreeBSD on GPT/UFS, Linux cloud images) and
FreeBSD/i386 guests on bhyve, on
ZFS clones or file copies, with host-only networking. Not supported: guest
internet access (other than through an optional package proxy), NAT, DHCP,
OS installers, VM checkpoints, and ZFS-root guests.
