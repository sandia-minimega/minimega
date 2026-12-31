---
description: Add a check to the live test that runs the router sandwich, write a Go test for one command, and learn how a contribution to minimega goes from an issue to a release.
---

# Chapter 22: Testing and contributing

This last chapter uses the course's own router sandwich to test minimega. The
live tests of the repository boot real VMs, run the script of Chapter 3, and
check what it prints. You add a check to that test case, and then write a Go
test for one command, which needs no VM. The chapter then shows what a
contribution to minimega looks like, from the first issue to the release that
ships it. At the end, you have two tests, you know how they are run and kept
stable, and you know where your first patch goes.

This chapter assumes the sandwich from [Chapter 3](03-router-sandwich.md). It
needs a source checkout built with `./scripts/build.bash` (see
[Installation](../../articles/installing.md#build-from-source)). Skip the
`git checkout` line of that section and stay on `master`, because the release
tags do not have these tests. There is no chapter script. The test case is the
script from Chapter 3.

## How the live tests run the sandwich

The script `tests/live/run.sh` builds a small guest image, starts minimega from
a Docker image, and boots a topology of 23 VMs. It then runs the Go tests in
`tests/live/core/`. They send commands to minimega over the command socket, as
`minimega -e` does.

One phase of these tests, `DocsScripts`, runs the chapter scripts of this course
with `read`. Open `tests/live/core/docs_test.go` and find the list
`docsScripts`. The sandwich is one line of that list:

```go
{path: "03-router-sandwich", want: []string{"router | RUNNING | [net_left"}},
```

`path` names the script, and `want` lists the texts that its output must
contain. The test case fails if a text is missing or a command of the script
returns an error.

The text in this line comes from the last command of the script,
`.columns name,state,vlan,ip vm info`. The test joins the columns of a table
with ` | ` and no padding, so it sees this output, with the rows in any order:

```text
name | state | vlan | ip
router | RUNNING | [net_left (101), net_right (102)] | [10.0.0.1, 10.0.1.1]
vm-left | RUNNING | [net_left (101)] | [10.0.0.2]
vm-right | RUNNING | [net_right (102)] | [10.0.1.2]
```

## Add a check

The script waits until all three agents are connected, but its output does not
show them. In Chapter 3, `cc` on its own printed the number of agents. Add it
as the last line of
`doc/content/training/miniclass/scripts/03-router-sandwich.mm`:

```minimega
cc
```

`cc` prints a table with a `clients` column and one row. Add both lines of that
table to `want`:

```go
{path: "03-router-sandwich", want: []string{"router | RUNNING | [net_left", "clients\n3\n"}},
```

Two commands check your change without a VM:

```bash
source scripts/env.bash
go test ./cmd/minimega -run '^TestDocs'
go vet -tags live ./tests/live/...
```

The first compiles every line of every example script, so it catches a mistyped
command. The second compiles the live tests.

## Run the live test

!!! warning "The live tests delete the base directory"
    `run.sh` uses `/tmp/minimega` and deletes it before and after the run. If
    the directory holds files, such as the images of this course, `run.sh`
    refuses to start unless `LIVE_FORCE=1` is set. Do not set it on your lab
    host. Run the live tests on a second host.

The host needs Linux with KVM, Docker, Go, the `openvswitch` kernel module, and
16 GB of memory. Build an image from your checkout, and then run only the
sandwich:

```bash
docker build -t minimega:dev -f docker/Dockerfile .
sudo LIVE_PULL=0 LIVE_TEST_ARGS='-test.run TestLive/DocsScripts/03-router-sandwich$' \
  tests/live/run.sh minimega:dev
```

The run ends with `PASS` or `FAIL`. The output of the script is in
`live-artifacts/docs-03-router-sandwich.txt`. If a check fails, compare that
file with the texts in `want`.

If you have no such host, CI runs the chapter scripts for you. It does so when a
pull request changes a `.mm` script of the documentation or a file in
`tests/live/`, and is not a draft.

## Test one command without a VM

Most of what a command does needs no VM. minimega itself holds the description
of a router, for example, and the VM only receives a copy. The Go tests in
`cmd/minimega` check such behavior with a fake VM.

Save this test as `cmd/minimega/sandwich_test.go`, and format it with
`gofmt -w cmd/minimega/sandwich_test.go`:

```go
package main

import (
    "strings"
    "testing"
)

// The description of a router shows the DHCP range that a command set.
func TestSandwichDHCPRange(t *testing.T) {
    ns, _ := rtrTNamespace(t)

    runCmdOK(t, ns, "router rtr dhcp 10.0.1.0 range 10.0.1.2 10.0.1.254")

    got := runCmdOK(t, ns, "router rtr")[0].Response
    for _, want := range []string{"Low address:    10.0.1.2\n", "High address:   10.0.1.254\n"} {
        if !strings.Contains(got, want) {
            t.Errorf("router rtr = %q, want %q in it", got, want)
        }
    }

    if got, want := runCmdErr(t, ns, "router nosuch"), "vm not found: nosuch"; got != want {
        t.Errorf("error = %q, want %q", got, want)
    }
}
```

- `rtrTNamespace` makes a namespace with one fake VM, `rtr`, and removes it
  when the test ends.
- `runCmdOK` runs a command line and returns the responses. An error in a
  response fails the test.
- `runCmdErr` runs a command line that must fail, and returns the error.

Run the test:

```bash
go test ./cmd/minimega -run '^TestSandwichDHCPRange$'
```

The output starts with `ok`. Now check that the test can fail. In
`cmd/minimega/router.go`, find the line that prints `High address`, and change
`d.high` to `d.low`. Run the test again. Among the log messages, the output now
has these lines, shortened here:

```text
--- FAIL: TestSandwichDHCPRange (0.00s)
    sandwich_test.go:17: router rtr = "...High address:   10.0.1.2\n...", want "High address:   10.0.1.254\n" in it
```

Undo the change in `router.go`. A test that you never saw fail may check
nothing.

## Keeping tests stable

The suite follows a few rules, and these two tests followed them:

- Check only the text that the test is about. IDs, UUIDs, tap names, uptime,
  leases, and anything timed will not match twice. The `want` text for the
  router row stops before the VLAN tag, because minimega allocates tags in
  whatever order it first sees the aliases.
- Never depend on the VM ID counter, because it survives `clear all`.
- Wait for a condition, not for a fixed time. The script of Chapter 3 polls
  minimega until every VM has an agent and an address, and a Go test waits with
  `internal/polltest`.
- Check behavior in the lowest layer that can check it. A Go test of one
  command is faster than a live test, and it runs on every pull request.

## Contributing

minimega is developed on GitHub as
[sandia-minimega/minimega](https://github.com/sandia-minimega/minimega).
The
[contributing guide](https://github.com/sandia-minimega/minimega/blob/master/.github/CONTRIBUTING.md)
in the repository is the authority, and the
[development guide](../../articles/contributing.md) adds the practices that it
does not cover. This is the short version.

Open an issue before a change that is not trivial, so that the design can be
discussed first.

A change must bring its evidence with it. Format Go code with `gofmt`, and
follow the style of the file that you change. If a Go unit test is possible,
add one for new behavior. If only a real guest can show the behavior, add a
live test. `./scripts/check.bash`, `./scripts/test.bash`, and `make lint`
must pass. Run `make install-dev` once before the first `make lint`. CI also
runs `./scripts/all.bash`.

If a change touches the patterns or the help text of a command, the command
reference pages and `lib/minimega.py` change with it. `./scripts/build.bash`
and `./scripts/doc.bash` generate these files, and Git ignores them, so they
are not part of the commit.

Documentation is part of the change, not a follow-up. Before you push, build
it with `./scripts/docs.bash build`. This command fails on a broken link to a
page or an anchor within the documentation, but it does not check external
links.

Commit messages and pull request titles use
[Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/):
`type(scope): subject`, for example `fix(minicli): ...` or
`feat(router): ...`. The scope is optional. To close an issue, put a keyword
such as `closes #NNN` in the description of the pull request.

Fork the repository, commit on a branch, and open a pull request against
`master`. A pull request has one commit on top of `master`, unless separate
commits are easier to review. A maintainer reviews the pull request. minimega
is GPLv3, and new code must use the same license or a compatible license.

## Releases

The maintainers make releases through GitHub Actions, and they coordinate each
release in a pull request that bumps the `VERSION` file. Patch releases need a
passing CI run and an approval, minor releases add a 48-business-hour window
for objections, and major or breaking releases need two maintainer approvals
and a week.

After the release PR is merged, a maintainer runs the release workflow by
hand, which creates a draft GitHub release with its artifacts. When a
maintainer publishes the draft, a second workflow uploads the Python package
to PyPI, so you can keep `pip install minimega` and your daemon at the same
version. The [release process](../../articles/developer/releases.md) has the
exact rules, including the conditions for an emergency release to skip the
wait.

## What you built

- A new check in the live test of the router sandwich. If the script does not
  print three connected agents, the test fails.
- A Go test for the DHCP range of a router, which needs no VM.
- The habits that keep a test stable across runs and hosts.
- The route for a contribution: issue, tests, docs, pull request, review,
  release.

## Where to read more

- [Testing](../../articles/testing.md): the kinds of tests, how to run each
  one, the helpers, and the checks in CI.
- [`tests/live/README.md`](https://github.com/sandia-minimega/minimega/blob/master/tests/live/README.md):
  the live test groups and the options of `run.sh`.
- [Contributing](../../articles/contributing.md)
- [Releases](../../articles/developer/releases.md)
- [Python API](../../articles/python.md#regenerating-the-bindings) for what
  `./scripts/doc.bash` regenerates.
