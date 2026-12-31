# AGENTS.md

This repository holds minimega, a Go platform that launches and manages KVM
virtual machines, Firecracker microVMs, containers, and Android emulators on
one host or a cluster. The module is `github.com/sandia-minimega/minimega/v2`.

## Read first

| Task | Read |
|---|---|
| Learn how minimega behaves for an operator: flags, namespaces, VM lifecycle, Docker, systemd | [`skills/minimega/SKILL.md`](skills/minimega/SKILL.md) |
| Build or test on macOS or Windows | [`.devcontainer/README.md`](.devcontainer/README.md) |
| Change locking, namespaces, status updates, releases, or dependencies | The article for the topic in [`doc/content/articles/developer/`](doc/content/articles/developer/) |
| Write or run a minitest | [`doc/content/articles/minitest.md`](doc/content/articles/minitest.md) |
| Change VM lifecycle, networking, minirouter, or miniccc | [`tests/live/README.md`](tests/live/README.md) |
| Change Firecracker VMs | [`doc/content/articles/firecracker.md`](doc/content/articles/firecracker.md) and [`tests/firecracker/README.md`](tests/firecracker/README.md) |
| Open or update a pull request | [`.github/CONTRIBUTING.md`](.github/CONTRIBUTING.md) |

The code is the authority. When a change makes one of these files wrong,
correct the file in the same change.

## Commands

The scripts need GNU/Linux. On macOS or Windows, use the development
container. `.devcontainer/run.sh` runs a command or the standard checks in
that container from a macOS or Linux host.

```bash
source scripts/env.bash        # once for each shell: binaries go to ./bin
go test ./pkg/minicli          # run the narrowest test first
go test -race ./cmd/minimega -run '^TestName$'
./scripts/check.bash           # gofmt and go vet
./scripts/test.bash            # all unit tests, with -race
make lint                      # prek hooks on every file; first: make install-dev
./scripts/build.bash           # every binary, into ./bin
```

- Use `-race` for concurrency, namespace, meshage, and VM lifecycle changes.
- Before you submit, run `./scripts/check.bash`, `./scripts/test.bash`, and
  `make lint` for a Go change, and `make lint` for any other change.
- `./scripts/all.bash` runs the check, build, test, and documentation steps.
  The build and documentation steps write git-ignored files.

### Functional tests

These need root on an isolated Linux host, because they change the network,
mount, and cgroup state of the host.

minitest runs command files in `tests/` against a running minimega and writes
a `.got` file beside each `.want` file:

```bash
sudo ./bin/minitest -dir tests -run '^vm_uuid$'
diff -u tests/vm_uuid.want tests/vm_uuid.got
```

- Always give `-run`. Without it, minitest runs every file below `tests/` that
  is not a `.want` or `.got` file, also the files in `tests/live/`.
- minitest visits a subdirectory only when a file in the `-dir` directory
  matches `-run`. For a test in `tests/distributed/`, pass
  `-dir tests/distributed`.
- A mismatch prints `got != want`, and minitest still exits with status 0.
  Compare the files yourself. Read a `.got` file before you make it the
  `.want` file.

The live tests boot KVM topologies from a minimega Docker image. They also
need Docker, Go, `/dev/kvm`, and the `openvswitch` kernel module:

```bash
sudo LIVE_PULL=0 tests/live/run.sh minimega:dev
go vet -tags live ./tests/live/...
```

Keep `topology.mm` and `topology_test.go` of each group in `tests/live/` in
sync. Add a live test when a change affects VM lifecycle, networking,
minirouter, miniccc, container, or pipe behavior.

### Writing tests

- Use the standard `testing` package, `go-cmp`, `rapid`, and `goleak`. Do not
  add testify or a mock generator.
- For a missing command, skip with [`internal/testenv`](internal/testenv/) and
  not with `t.Skip`, so that the test fails in CI. A test that needs root calls
  `RequirePrivileged`. `./scripts/test-privileged.bash <profile>` runs these
  tests.
- Wait with [`internal/polltest`](internal/polltest/), not with a loop or a
  fixed sleep.
- In `cmd/minimega`, run a command line with `runCmd`, `runCmdOK`, or
  `runCmdErr` (`runcmd_test.go`). They follow the command socket path.
- A package whose tests start goroutines has a `TestMain` with
  `goleak.VerifyTestMain`. Stop what a test starts in `t.Cleanup`.
- CI fails for a function in `cmd/` or `internal/` that nothing reaches
  (`./scripts/deadcode.bash`, with the allowlist `scripts/deadcode-allow.txt`).
  It also fails for a package under its floor in
  `.github/coverage-floors.yml`, or for a daemon under its floor in
  `.github/coverage-floors-tier2.yml`. When tests raise the coverage of a
  package, raise its floor.
- `./scripts/fuzz.bash` runs each fuzz target for `FUZZTIME` (default 2m).

## Generated files

Regenerate these files; do not edit them.

| File | Command |
|---|---|
| `cmd/minimega/vmconfiger_cli.go` | `go install ./cmd/vmconfiger && go generate ./cmd/minimega`, after `source scripts/env.bash` |
| `internal/android/emupb/*.pb.go` | `./scripts/android_proto.bash` |
| `doc/content/reference/minimega.md`, `doc/content/reference/minirouter.md`, `lib/minimega.py` (git-ignored) | `./scripts/build.bash && ./scripts/doc.bash` |

`vmconfiger` reads the `BaseConfig`, `KVMConfig`, `ContainerConfig`,
`AndroidConfig`, and `FirecrackerConfig` structs. To add a `vm config` field,
add a struct field of type `string`, `int64`, `uint64`, `bool`, `[]string`, or
`map[string]string`. Other types need hand-written handlers and `WriteConfig`
code. The field's comment becomes the help text, and a last comment line
`Default: <value>` sets the default. Also add the field to the `String()`
method of the struct, or `vm config` does not print it. For a slice or map
field, also make a deep copy in the `Copy()` method of the struct, or a later
`vm config` can change VMs that exist.

## Rules

- **User-visible changes.** When command syntax, command output, or a startup
  flag changes, update the help text of the handler (it becomes the API
  reference) and each article in `doc/content/articles/` that shows the old
  behavior. Update
  `skills/minimega/` only when a statement in it becomes false; the skill
  points to the help and the articles and does not repeat them.
- **Skills.** When you add, remove, or rename a skill, update
  `.claude-plugin/marketplace.json`, and the commands in
  `doc/content/articles/ai-agents.md` and `README.md`.
- **Command output is an interface.** phēnix, FIREWHEEL, and user scripts
  parse it. Keep the columns and formats of existing commands, or state the
  change in the pull request.
- **Startup flags.** Flags are registered in `cmd/minimega/main.go` and
  `pkg/minilog/minilog.go`. When you add or change one, also check its `MM_*`
  mapping in `cmd/minimega/environment.go` (and `registerEnvironmentFlags` in
  `environment_test.go`) and every launcher:
  `docker/start-minimega.sh`, `misc/daemon/minimega.service`,
  `misc/daemon/minimega.conf`, and `misc/daemon/minimega.init`. Then update
  `docker/README.md` and `skills/minimega/references/configuration.md`.
  `deploy launch` gives the remote nodes the current value of each flag, sets
  their `-headnode` to the launching host, and sets `-nostdin`. A
  `deploy flags` list replaces them (`deployGetFlags` in
  `cmd/minimega/deploy.go`).
- **Concurrency.** minimega makes heavy use of concurrency. When you change
  code that takes a lock, make sure that it takes the locks in the order that
  [`doc/content/articles/developer/locking.md`](doc/content/articles/developer/locking.md)
  gives.
- **Errors.** Report invalid configuration and failed operations through the
  response and log patterns of the nearby code. Add no silent fallback.
- **Documentation paths.** When you rename, move, or delete a page in
  `doc/content/`, add its old path to the redirects table in `zensical.toml`.
- **Legacy documentation.** Leave `doc/content/releases/`,
  `doc/content/presentations/`, and `doc/content/legacy/` as they are. A change
  to metadata only (front matter or a `meta.yml` file) is allowed.
- **Dependencies.** Run `go mod tidy` or change a dependency only when that is
  the task. `scripts/licenses.bash` writes `LICENSES/go/`; update the other
  files in `LICENSES/` by hand when bundled code that is not a Go module
  changes.
- **New source files.** Copy the copyright header of `cmd/minimega/main.go`,
  with the current year.
- **Names.** Write project names in lowercase in prose: minimega, miniccc.
- **Repository contents.** Commit no VM images, packet captures, keys, or
  credentials.

## Commits and pull requests

[`.github/CONTRIBUTING.md`](.github/CONTRIBUTING.md) has the full procedure
and the commit types. In short:

- Commit messages and pull request titles are Conventional Commits:
  `type(scope): subject`.
- A branch name has only letters, digits, `-`, and `_`, such as
  `feat-add-user-authentication`. The commit hook refuses a name with `/` and
  refuses commits on `master`.
- Rebase on upstream `master`. A pull request has one commit, unless separate
  commits are easier to review. To update it, amend the commit and push with
  `--force-with-lease`.
- Add a `Co-authored-by` trailer for each AI agent that contributed.
- Fill in [`.github/pull_request_template.md`](.github/pull_request_template.md),
  and list the checks that you ran and their results.
- After you change a `uses:` line in a workflow, run `gh actions-lock` and
  commit `.github/workflows/actions.lock` with the workflow. Do not edit the
  lockfile by hand.
- When build inputs, generated outputs, dependencies, or packaging change,
  update each workflow in `.github/workflows/` that uses them.
- Publish no artifacts, change no `VERSION`, create no tags, and use no
  release credentials unless the user asks. You can push a branch to a fork,
  also when the workflows of the fork then publish packages to the registry
  of the fork.
