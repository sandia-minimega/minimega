# AGENTS.md

## Project and scoped guidance

minimega is a Go platform for managing KVM virtual machines, Android emulators,
Linux containers, networks, and distributed experiments. The root module is
`github.com/sandia-minimega/minimega/v2` and requires Go 1.24 or newer.

Read the guide that matches the task instead of rediscovering repository
behavior:

- Read [`skills/minimega/SKILL.md`](skills/minimega/SKILL.md) before answering
  minimega usage questions or changing startup flags, CLI commands, namespaces,
  VM lifecycle, networking, file transfer, miniccc, miniweb, Docker or systemd
  configuration, or phēnix/FIREWHEEL integration. See
  [Development and validation](#development-and-validation) for minitest.
- Read [`.devcontainer/README.md`](.devcontainer/README.md) before building or
  testing on macOS or Windows.
- Read the relevant article in
  [`doc/content/articles/developer/`](doc/content/articles/developer/) before
  changing locking, namespaces, naming, status updates, or dependencies.
- Read [`.github/CONTRIBUTING.md`](.github/CONTRIBUTING.md) before opening or
  updating a pull request.

Treat the implementation as authoritative. Update task-specific guidance when a
behavior change makes it stale.

## Repository map

- `cmd/`
  - [`cmd/minimega/`](cmd/minimega/) contains the main daemon, CLI handlers,
    namespaces, scheduling, and VM lifecycle.
  - Companion binaries are `apigen`, `miniccc`, `minifuzzer`,
    `minirouter`, `minitest`, `miniweb`, `nfcat`, `passwordify`, `powerbot`,
    `protonuke`, `pyapigen`, `rfbplay`, `rond`, `vmbetter`, `vmconfiger`, and
    `vncdrone`.
  - [`cmd/plumbing/`](cmd/plumbing/) contains support commands excluded from
    canonical build and test loops.
- [`internal/`](internal/) contains private packages: `android`, `bridge`,
  `gonetflow`, `iomeshage`, `meshage`, `miniplumber`, `minitunnel`, `nbd`,
  `nscapture`, `pcapfile`, `qemu`, `qmp`, `recovery`, `ron`, `version`, `vlans`,
  `vmconfig`, and `vnc`.
- [`pkg/`](pkg/) contains reusable packages: `minicli`, `miniclient`, `minilog`,
  `minipager`, and `ranges`.
- [`tests/`](tests/) contains minitest command files and matching `.want`
  expectations, including distributed tests.
- [`scripts/`](scripts/) contains canonical check, build, test, documentation,
  install, and cleanup scripts.
- [`doc/content/`](doc/content/) contains Markdown articles, presentations,
  training material, and static content.
- [`.devcontainer/`](.devcontainer/) provides Linux source-build and unit-test
  tooling for macOS and Windows hosts.
- [`docker/`](docker/), [`misc/daemon/`](misc/daemon/), and
  [`packaging/`](packaging/) contain container, service, Debian, and RPM
  configuration.
- [`packages/`](packages/) contains maintained local module forks;
  [`web/`](web/) bundles Bootstrap, Font Awesome, Glyphicons, jQuery,
  DataTables, D3, grapher, mxGraph (`web/grapheditor/`), noVNC and xterm.js.
- [`lib/`](lib/) contains Python package metadata; `lib/minimega.py` is
  generated.

Useful references are the
[hosted documentation](https://sandia-minimega.github.io/minimega/), the
[generated API documentation](https://sandia-minimega.github.io/minimega/reference/minimega/),
[`doc/content/articles/installing.md`](doc/content/articles/installing.md),
and [`doc/content/articles/usage.md`](doc/content/articles/usage.md).

## Development and validation

Use a native Linux host for privileged runtime tests. On macOS or Windows, use
the repository development container for Linux builds and unit tests; do not run
the Linux-oriented scripts directly on the host.

Initialize each shell:

```bash
source scripts/env.bash
go version
```

During iteration, run the narrowest relevant test:

```bash
go test ./pkg/minicli
go test ./cmd/minimega -run '^TestName$'
go test -race ./cmd/minimega -run '^TestName$'
```

Use `-race` for concurrency, namespace, meshage, and VM lifecycle changes.
Before submitting a Go change, run:

```bash
./scripts/check.bash
./scripts/test.bash
git diff --check
```

`./scripts/test.bash` writes a combined cover profile to `coverage.out` (set
`COVERPROFILE` to change the path). View it with
`go tool cover -html=coverage.out` or summarize it per package with
`./scripts/coverage.bash coverage.out`. Set `JUNITFILE` to also write a JUnit
report through `gotestsum`. The Test workflow sets it, annotates failing tests,
adds the test and coverage summaries to its job summary, and uploads the JUnit
report, profile, and HTML coverage report as the `test-results` artifact.

Test helpers:

- [`internal/testenv`](internal/testenv/): `RequireCommands` and `Skipf` skip
  a test on a laptop. If `CI` is set, they fail it. `RequirePrivileged` runs a
  test that needs root only with `MM_TEST_PRIVILEGED=1`, and `NetNS` gives it
  a network namespace of its own. `./scripts/test-privileged.bash <profile>`
  runs those tests as root.
- [`internal/polltest`](internal/polltest/): use `Until`, `UntilWithin`, or
  `Within` in place of a hand-written wait loop.
- `cmd/minimega` tests run a command line with `runCmd`, `runCmdOK`, or
  `runCmdErr` (`runcmd_test.go`), which follow the command socket path.
- A package whose tests start goroutines has a `TestMain` with
  `goleak.VerifyTestMain`. Stop what a test starts in `t.Cleanup`.
- Tests use the standard `testing` package, `go-cmp`, `rapid`, and `goleak`.
  Do not add testify or a mock generator.

The Test workflow also fails on these:

- A function in `cmd/` or `internal/` that nothing reaches. Run
  `./scripts/deadcode.bash`. The allowlist is `scripts/deadcode-allow.txt`.
- A library or a tool under its coverage floor in
  [`.github/coverage-floors.yml`](.github/coverage-floors.yml). The live test
  job checks the daemons against
  [`.github/coverage-floors-tier2.yml`](.github/coverage-floors-tier2.yml).
  When tests raise the coverage of a package, raise its floor.

`./scripts/fuzz.bash` runs each native fuzz target for `FUZZTIME` (default
2m). The Fuzz workflow runs it each week.

Run `./scripts/all.bash` when the change affects full builds or generated
documentation. The scripts assume GNU/Linux and regenerate ignored binaries,
version metadata, generated API Markdown, Python bindings, and distributions; inspect the
worktree afterward and clean only unwanted outputs.

### minitest functional tests

Run minitest only on a suitable isolated Linux host. Each test is an
extensionless command file under [`tests/`](tests/) with a matching `.want`
file; the runner writes ignored `.got` output.

```bash
sudo ./bin/minitest -dir tests -run '^vm_uuid$'
diff -u tests/vm_uuid.want tests/vm_uuid.got
```

An expectation mismatch prints `got != want` but does not produce a failing exit
status. Automation must inspect the output or explicitly compare `.got` and
`.want`. Use `.filter`, `.columns`, and `.annotate false` to remove unstable
fields, and never accept `.got` without reviewing it.

### Live integration tests

[`tests/live/`](tests/live/) boots KVM topologies from a minimega Docker image
and drives them over the command socket. On `master`, CI runs it after the
Docker workflow publishes an image. On a pull request, the live test job
builds the image itself. It needs root, Docker, `/dev/kvm`, and the
`openvswitch` module. Each test group is a sub-folder (a `topology.mm` plus its `//go:build
live` Go tests); `tests/live/harness/` is the shared helper package, and
`tests/live/core/` is the 23-VM group; the guest image is built by the
image's own `vmbetter` from `tests/live/image/live.conf`. CI caches the guest
and replaces its agents with the image's. See
[`tests/live/README.md`](tests/live/README.md).

```bash
sudo LIVE_PULL=0 tests/live/run.sh minimega:dev
go vet -tags live ./tests/live/...
```

Keep each group's `topology.mm` and `topology_test.go` in sync (for example
`tests/live/core/topology.mm` and `tests/live/core/topology_test.go`), and
extend the live tests when a change affects VM lifecycle, networking,
minirouter, or miniccc behavior.

## Change conventions

- Run `gofmt` on changed Go files and follow nearby package and test patterns.
- Preserve lowercase project names in prose.
- Update CLI help, API documentation, articles, examples, and integration
  guidance when user-visible behavior changes.
- For new source files, use the current `cmd/minimega/main.go` copyright header as
  the reference and set the year to the current calendar year.
- Keep command registration, handlers, generated API Markdown, Python bindings,
  and external callers aligned when command syntax or output changes.
- Do not directly edit `cmd/minimega/vmconfiger_cli.go`,
  `internal/version/version.go`, generated API Markdown, or `lib/minimega.py`.
  Regenerate API Markdown and Python bindings with `./scripts/doc.bash` after
  building the documentation tools.
  Regenerate VM configuration handlers with:

  ```bash
  source scripts/env.bash
  go install ./cmd/vmconfiger
  go generate ./cmd/minimega
  ```

- Files under [`doc/content/`](doc/content/) use Markdown for documentation
  content.
- Files under [`doc/content/releases/`](doc/content/releases/) and
  [`doc/content/presentations/`](doc/content/presentations/) are legacy
  documentation; do not modify or update them.
- Do not run `go mod tidy` or change dependencies unless dependency maintenance
  is the task. Preserve license notices in `LICENSES/` and `packages/`.
  `scripts/licenses.bash` generates `LICENSES/go/` from the Go build; update
  the other `LICENSES/` files by hand when bundled non-module code changes.
- Surface invalid configuration and operational errors through existing response
  and logging patterns; do not add silent fallbacks.
- Never add credentials, keys, proprietary data, VM images, packet captures, or
  other sensitive artifacts.

## Concurrency and command invariants

When changing [`cmd/minimega/`](cmd/minimega/):

- Route asynchronous command execution through `runCommands`; do not call
  `minicli.ProcessCommand` directly.
- Acquire locks in this order: `cmdChannel`, `vlanUseLock`, `vmLock`,
  `VM.lock`, then other locks. minimega locks precede locks in other packages.
- Use exported `VMs` and namespace helpers instead of directly accessing global
  maps or namespace state.
- Lowercase helpers may require an existing lock; preserve `// LOCK: ...`
  annotations at non-obvious call sites.
- Do not call `ron` operations while holding a VM lock except where existing
  code explicitly documents safety.
- Use the existing status-update mechanism and `meshageStatusPeriod` for
  long-running distributed work.

## CI, releases, and pull requests

When build inputs, generated outputs, dependencies, or packaging change, update
every affected workflow under [`.github/workflows/`](.github/workflows/). Do not
publish artifacts, change `VERSION`, create tags, or use release credentials
unless explicitly requested. Packages that a fork's own workflows publish to
that fork's registry when you push a branch to the fork (for example
`ghcr.io/<fork-owner>/minimega:<branch>`) are exempt; pushing branches to a
fork is allowed.

- Follow [`.github/CONTRIBUTING.md`](.github/CONTRIBUTING.md) and
  [`.github/pull_request_template.md`](.github/pull_request_template.md).
- Workflows refer to actions by full version tag, and
  `.github/workflows/actions.lock` pins the commits. After a `uses:` change,
  run `gh actions-lock` and commit the lockfile with the workflow. Do not edit
  the lockfile by hand (see "Updating Actions" in
  [`.github/CONTRIBUTING.md`](.github/CONTRIBUTING.md)).
- Use `type(scope): subject` for commit messages and pull request titles.
- Use slash-free branch names such as `feat-add-user-authentication`.
- Rebase onto upstream `master`; most pull requests should contain one commit.
  Amend updates and use `--force-with-lease`, never `--force`.
- Add a `Co-authored-by` trailer for each contributing AI agent.
- Keep pull requests focused, update tests and documentation, self-review for
  sensitive data, and report exact validation.
