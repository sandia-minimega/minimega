---
description: Which tests minimega has, how to run each kind, how to write a test for a command, and what to do when a coverage or dead code check fails.
status: new
---

# Testing

minimega has unit tests, root tests, live tests, and fuzz tests. To run them,
you need a source checkout and the packages for a source build (see
[Installation](installing.md#build-from-source)). Skip the `git checkout` line
there and stay on `master`: a release tag has fewer tests.

## The kinds of tests

| Kind | What it checks | Where it lives | Where it runs in CI |
|---|---|---|---|
| Unit tests | A function, or a command with fake VMs, host tools, and mesh peers | `_test.go` files beside the code in `cmd/`, `internal/`, and `pkg/` | Test workflow, `Run Tests` job |
| Root tests | Code that changes the host: taps, Open vSwitch, disk images, and network namespaces | The same files, in tests that call `RequirePrivileged` | Test workflow, `Run Privileged Tests` job |
| Live tests | A minimega from the Docker image that runs KVM VMs, containers, or a mesh of two nodes | `tests/live/` | Live Tests workflow, one job for each group |
| Fuzz tests | Parsers and message handlers with random input | `Fuzz` functions in the same `_test.go` files | Fuzz workflow, each week |

The Test and Live Tests workflows run on every pull request and every push to
`master`, except that a pull request that changes only documentation pages
skips the live tests.

Test each behavior once, in the lowest layer that can check it: a live test
only for what a guest sees or does, and a root test only for the use of a
kernel feature or a host tool.

## Run the unit tests

Run the narrowest test first, and the full set before you open a pull request:

```bash
source scripts/env.bash        # once for each shell
go test ./pkg/minicli          # one package
go test -race ./cmd/minimega -run '^TestNamespaceHosts$'
./scripts/test.bash            # all unit tests, with -race
```

On macOS or Windows, use the
[development container](https://github.com/sandia-minimega/minimega/blob/master/.devcontainer/README.md).
From a macOS or Linux host, `run.sh` runs one command in it:

```bash
.devcontainer/run.sh go test ./pkg/minicli
```

## Run the root tests

!!! warning
    The root tests change the bridges, taps, and mounts of the host. Run them
    on an isolated Linux host.

```bash
./scripts/test-privileged.bash --list    # the packages that have root tests
./scripts/test-privileged.bash privileged.out internal/bridge
```

The second command writes a coverage profile to `privileged.out`. Without a
package, it tests every package in the list.

The script uses `sudo` and sets `MM_TEST_PRIVILEGED=1`. Without that variable a
root test skips, and with it a missing host tool fails the test.
[`scripts/ci-test-deps.bash`](https://github.com/sandia-minimega/minimega/blob/master/scripts/ci-test-deps.bash)
lists the Ubuntu packages that the tests need.

## Run the live tests

The live tests need root on a Linux host with KVM, Docker, Go, and the
`openvswitch` kernel module:

```bash
docker build -t minimega:dev -f docker/Dockerfile .
sudo LIVE_PULL=0 tests/live/run.sh minimega:dev
```

`tests/live/run.sh` deletes `/tmp/minimega`, and refuses to start if that
directory holds files.
[`tests/live/README.md`](https://github.com/sandia-minimega/minimega/blob/master/tests/live/README.md)
describes the test groups, the options of `run.sh`, and how to add a check.

Without KVM, you can still compile the live tests and test their helpers:

```bash
go vet -tags live ./tests/live/...
go test ./tests/live/harness
```

## Run the fuzz tests

```bash
# one target
go test ./pkg/minicli -run '^$' -fuzz '^FuzzCompile$' -fuzztime 30s
# every target in turn, 10 seconds each
FUZZTIME=10s ./scripts/fuzz.bash
```

Go saves a failing input in `testdata/fuzz/` of the package. Commit that file
with the fix, and the unit tests run it from then on.

## Write a test for a command

The tests in `cmd/minimega` run a command line the way the command socket does.
`runCmdOK` returns the responses and fails the test if one has an error,
`runCmdErr` returns the error and fails the test if there is none, and `runCmd`
accepts either.

```go
// A UUID belongs to one VM, so a launch of two VMs with a UUID queues nothing.
func TestLaunchTwoVMsWithUUID(t *testing.T) {
    ns := nsTNew(t, "uuid")
    runCmdOK(t, ns, "ns queueing true")
    runCmdOK(t, ns, "vm config uuid a5082fed-bc6f-4f77-8c1b-692ce5ef6302")

    want := "cannot launch multiple VMs with a pre-configured UUID"
    if got := runCmdErr(t, ns, "vm launch kvm 2"); got != want {
        t.Errorf("error = %q, want %q", got, want)
    }
    if got := runCmdOK(t, ns, "ns queue")[0].Response; got != "" {
        t.Errorf("queue = %q, want no VMs", got)
    }
}
```

`nsTNew` makes a namespace that only this test sees, and removes it when the
test ends. The `_logic_test.go` files have more helpers, such as fake VMs and
routers. Read the tests of a similar command before you write a new helper.

A few rules:

- Compare only the fields that the test is about, not a full table. Process
  IDs, generated UUIDs, and times change from run to run.
- Restore each global variable that the test changes with `t.Cleanup`.
- Break the code once, and check that the test fails.
- Start the comment of a test for a bug with `// Bug:`, and describe the bug.

## Helper packages

- `internal/testenv` skips a test when a host tool or root is missing.
  `RequireCommands` fails the test in CI instead.
- `internal/polltest` waits for a condition, in place of a fixed sleep.
- `internal/meshtest` provides in-memory mesh peers, with no sockets.

## Coverage floors and dead code

These checks in the Test and Live Tests workflows also fail a pull request:

| Check | What fails | What to do |
|---|---|---|
| `Check for dead code` step | A function in `cmd/` or `internal/` that no program and no test reaches | Remove the function. If an open pull request needs it, add it to `scripts/deadcode-allow.txt` with the number of that pull request. |
| `Check for dead code` step | An entry of `scripts/deadcode-allow.txt` that is in use or gone | Remove the entry. |
| `Check Coverage Floors` job | A library or a tool under its floor in `.github/coverage-floors.yml` | Add tests for the code that you changed. |
| `Check the coverage and save the guest` job | A daemon under its floor in `.github/coverage-floors-tier2.yml` | Add unit, root, or live tests for the code that you changed. |

Do not lower a floor to make a check pass. When your tests raise the coverage of
a package, raise its floor.

To run the dead code check and view the unit test coverage locally:

```bash
./scripts/deadcode.bash
./scripts/coverage.bash coverage.out
go tool cover -html=coverage.out
```

`./scripts/test.bash` writes `coverage.out`. The floors also count the root
tests, and for the daemons the live tests, so a local number can be lower than
the one in CI.

## See also

- [Contributing](contributing.md)
- [Live tests](https://github.com/sandia-minimega/minimega/blob/master/tests/live/README.md)
- [Development container](https://github.com/sandia-minimega/minimega/blob/master/.devcontainer/README.md)
- [Chapter 22 of the training course](../training/miniclass/22-testing-contributing.md)
