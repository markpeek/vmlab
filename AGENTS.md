# AGENTS.md

Guidance for coding agents working on vmlab. People are welcome to read it
too. The user guide (`docs/03-user-guide.md`), the architecture
(`docs/02-architecture.md`), `SECURITY.md` and `docs/testing.md` are the
references; this file covers how to change the code.

## The project

vmlab runs disposable FreeBSD and Linux VMs for kernel and driver testing on
FreeBSD/bhyve and Linux/QEMU-KVM hosts.

- `vmlabd` (`cmd/vmlabd`, `internal/daemon`, `internal/controller`) runs as
  root and owns every privileged action. Lab users reach it over a unix
  socket with one JSON request per connection (`internal/protocol`).
- `vmlab` (`cmd/vmlab`, `internal/client`) is the unprivileged client.
- `vmlab-supervise` and `vmlab-console` run the hypervisor and the serial
  console broker.
- `skills/vmlab` is the agent skill that operates labs; keep it in step with
  the commands.

## Checks

```sh
make            # build bin/
make test       # go test ./...
make ci         # what must pass before a commit: scripts/ci.sh
```

- `scripts/ci.sh` pins Go and golangci-lint versions and runs gofmt and
  goimports, `go vet` for both host platforms, golangci-lint, stylecheck,
  the tests with `-race`, a build of the lab-tagged tests, and govulncheck.
- Fix style problems with `go -C tools run ./stylecheck -fix ..` and
  formatting with `make fmt`.
- Golden files (`internal/controller/testdata`) record host commands and
  hypervisor arguments. After an intended change, regenerate them with
  `VMLAB_UPDATE_GOLDEN=1 go test ./internal/controller -run TestGolden` and
  read the diff: it is the review of what the host will run.
- `make test-lab` and the other native tests boot real guests and need root
  and a prepared host (`docs/testing.md`). Agents don't run them; give the
  user the command.

## Go style

`gofmt`, `goimports`, golangci-lint and `tools/stylecheck` enforce what they
can; follow the rest by hand.

Enforced by stylecheck:

- **Switch cases** in a value switch with constant cases are in alphabetical
  order, default last.
- **Struct literals** with three or more keyed fields put one field per line.
- **Field order:** a literal of a struct type defined in this module lists
  fields in the order the type declares them.
- **Names:** errors are `err`. A one-letter local name's scope spans at most
  15 lines; beyond that, name it for what it holds. Short names stay for
  receivers, a local sharing its type's receiver name (`c` for
  `*Controller`), `t`/`b`/`f`/`tb` testing parameters, `w` and `r` for
  writers and readers, `p` for a Read or Write buffer, and integer loop
  indexes `i` and `j`.

By convention:

- **Constants, not repeated string literals,** for protocol operations,
  modes, states and other closed sets (`protocol.VMStart`,
  `model.ProvisionSeed`).
- **Model values** are `vm` (`model.VM`), `kern` (`model.Kernel`) and `tmpl`
  (`model.Template`); table-test cases are `tc`.
- **Named `err` returns** that a deferred cleanup reads are never shadowed:
  in an inner block write `var x T` and `x, err = f()`.
- **Struct fields** are grouped by meaning, with a comment per group, and
  important fields first. Never reorder `model.KernelFile`: its JSON is part
  of a kernel's manifest hash.
- **Comments** say why, and name a function's parameters by their names.
  Doc comments start with the identifier.
- **Errors** say what failed and what to do, and name the VM, template,
  kernel or run: `no VM named t-1`, not a file path.

## Design rules

- **Protocol version** (`protocol.Version`): raise it when a request field is
  added, removed, renamed or changes meaning, or an operation is renamed or
  removed. A new operation or response field needs no change. Raise it at
  most once per push: compare with the pushed code
  (`git show origin/main:internal/protocol/protocol.go`), and if unpushed
  commits already raised it, add to that version's comment instead. Update
  the tests that hard-code the version.
- **Upgrades** (`vmlabd --check`, user guide 3.3). A changed default or a
  new setting needs nothing: the check finds both by comparing the
  effective settings with the record the running vmlabd saved. But when
  a value can be wrong for a host, like lab_cidr's old `192.0.2.0/24`,
  which lives on in files copied from the old example, or a new data disk
  total over the free space, add the doctor check that warns about it to
  `UpgradeReport`. Name a
  removed setting in config's `removedSettings` with its fix. When a
  change makes vm start refuse a VM it used to accept, add the condition
  to `startRefusal`, which vm start, the check and host doctor share;
  when it moves a VM, add that to `vmProblem`. When an upgrade needs a step that settings
  and state can't show, such as a changed rc script or systemd unit, a
  guest hook to reinstall in images, or a manual migration, raise
  `upgrade.Generation` and add a note in
  `internal/controller/upgrade.go`. The note checks whether this host
  needs the step and returns "" when it doesn't. Like the protocol
  version, raise it at most once per push: compare with
  `git show origin/main:internal/upgrade/upgrade.go`, and if unpushed
  commits already raised it, add notes at that generation.
- **Records** are versioned JSON (`schema_version`). New optional fields keep
  old records loading; don't bump the schema for them.
- **The daemon trusts nothing from requests or stored records** for paths:
  device and file paths are derived from validated names and configuration,
  and checked against what a record claims.
- **The host avoids parsing guest data.** Prefer seed provisioning and
  `volmode=dev` volumes over mounting or tasting guest disks; when the host
  must parse, document it in `SECURITY.md`.
- **Destructive operations** (destroying a non-disposable VM, removing
  templates or runs, resetting a TPM) need `confirm` in the request; the
  refusal is a `needsConfirm` error so the client can ask in a terminal.
- **Client output:** without `--json`, one readable line per change, tables
  or field lists for reads; failures on stderr as `vmlab: MESSAGE`, exit
  status 2. With `--json`, the full response on stdout.
- **A feature isn't done until its docs are:** the user guide, the
  architecture doc, `SECURITY.md` when the trust boundary moves,
  `config/vmlab.toml.example` for settings, the skill
  (`skills/vmlab/SKILL.md`, `references/commands.md`), `docs/testing.md`
  for new checks, and the upgrade report's notes or VM checks when an
  upgrade needs action (above).

## Working on a lab host

- Don't use `sudo`. Installing, restarting `vmlabd` and running root-only
  tests are the user's to do; say what to run.
- Don't change VMs, templates, kernels or runs you didn't create. Name test
  VMs `t-*`, destroy them when done, and list what you leave behind (run
  directories, templates, kernels, images) for the user to remove.
- Test a change against the installed daemon after the user installs it,
  covering what the change touched, and report the results as a table.

## Git

- Commit only when asked, on `main` unless told otherwise, and never push.
  Show the commit message before committing.
- Untracked notes at the repository root (plans, reviews, research such as
  `PLAN.md`) are working files; don't commit them.
- Commit messages:
  - A title of at most about 60 characters, in the imperative, saying what
    changed for the user or the code (`Add run list and run remove for
    collected runs`), not how it was done.
  - A blank line, then short `- ` bullets of what changed, one idea each.
    Leave out what the diff shows plainly.
  - Wrap the body at 72 columns, indenting a bullet's continuation lines
    by two spaces to line up with its text. `git log` indents the body,
    and 72 keeps it within 80 columns there and in mailed patches.
  - No `Co-Authored-By` or other trailers.
- One commit per change. A fix to a change that isn't pushed yet, such as
  one found while testing it, goes into that commit rather than a follow-up.
- Docs never cite commit hashes that aren't pushed; describe the change
  instead.
- The author identity comes from the repository's `.git/config`; check
  `git log -1 --format=%ae` after committing.
