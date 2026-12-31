---
description: Development practices for minimega contributors, which cover design discussions, code style, tests, documentation, naming, and licenses.
---

# Contributing and Development Guide

## Contributing code

minimega is an open source project and we welcome contributions from the
community.

The
[contributing guide](https://github.com/sandia-minimega/minimega/blob/master/.github/CONTRIBUTING.md)
in the repository is the authority for how to submit a change: forks, branch
names, commit messages, the checks to run, and pull requests. This article adds
development practices that the guide does not cover.

## Discuss your design

New ideas and better solutions to existing code are always welcome. Open a
GitHub issue before implementing a non-trivial change so the design and approach
can be discussed.

## Development style

minimega follows the formatting style enforced by the Go language
specification, and *generally* follows the programming style used by core Go
developers. There are exceptions, particularly in the few C files in the
codebase.

Unless the development in question is aimed at reformatting a piece of the
codebase, you should adhere to the style in that particular section of code.

The articles under `Development` in the navigation cover locking, namespaces,
status updates, dependencies, and releases.

## Tests

Add unit tests using Go's unit test framework whenever possible. Run
`./scripts/check.bash` and `./scripts/test.bash` before you open a pull
request. If your change applies to Windows binaries (`protonuke`, `miniccc`),
make sure it works on Windows as well.

[Testing](testing.md) shows how to run each kind of test and how to add one.

`./scripts/test.bash` writes a combined coverage profile to `coverage.out`.
View it with `go tool cover -html=coverage.out`, or summarize it per package
with `./scripts/coverage.bash coverage.out`.

The end-to-end tests in `tests/live/` boot a KVM topology from the minimega
Docker image and drive it over the command socket (see
[`tests/live/README.md`](https://github.com/sandia-minimega/minimega/blob/master/tests/live/README.md)).

## Documentation

Always include updates and additions to the documents, API help, and tutorials
(when appropriate) in your change.

Documentation is built with [Zensical](https://zensical.org/). The build needs
Python 3.11 or later. Build and preview it locally with:

```bash
python3 -m pip install -r doc/requirements.txt
./scripts/docs.bash serve
```

`scripts/docs.bash` builds the generated API reference with `apigen` and
`pyapigen`, checks the example scripts with `scripts/check-docs.py`, and then
runs Zensical. Use `./scripts/docs.bash build` for a single build with
Zensical's strict link and anchor validation. This command needs `pngquant` to
optimize the images. Both modes build minimega, so they require Linux and the
native build dependencies. On macOS or Windows, use
the devcontainer described in
[`.devcontainer/README.md`](https://github.com/sandia-minimega/minimega/blob/master/.devcontainer/README.md).
To render the Markdown alone, without the generated reference pages, run
`./scripts/zensical_build.py serve`.

Each page shows a tooltip for the terms in `doc/includes/glossary.md`. To
explain a new abbreviation on every page, add a line to that file. Start the
text of a content tab with words that name its variant, because the Markdown
copy of a page for AI agents has no tab labels.

Each page outside `reference/` shows its reading time under the title. The
build counts the prose outside code blocks and tables at 200 words a minute.
Keep a guide at 2,000 words or fewer, which is 10 minutes, and move reference
detail into a table or leave it to the generated reference.

The unit tests of `cmd/minimega` compile each example script (`.mm`) and each
command in a `minimega` code block, as `read <file> check` does. A block that
holds only commands has no prompt, unless the prompt must name the namespace
(`minimega[name]$`). In a block that also shows output, start each command with
`minimega$`. The same rule applies to shell commands, where the prompt is `$`.
A syntax summary with placeholders is not a command, so mark its block as
`text`. The live tests also run the chapter scripts of the training course that
need only KVM (see `tests/live/README.md`).

The
[Docs workflow](https://github.com/sandia-minimega/minimega/blob/master/.github/workflows/docs.yml)
validates pull requests and deploys `master` through GitHub Pages. Repository
administrators must select **GitHub Actions** as the Pages source in repository
settings. The workflow also checks external links on each push to `master`, each
week, and on a manual run.

## Naming conventions

The names of the project's components are always lower-case, even at the start
of a sentence. Use these spellings in documentation, commit messages, and
comments:

- minimega
- miniccc
- minirouter
- miniweb
- protonuke
- vmbetter
- powerbot

Good:

```text
minimega is a tool for managing virtual machines.
```

Bad:

```text
Igor, MiniMega, and MiniCCC work together to manage a cluster.
```

## Copyright

minimega is released under the GNU GPLv3. Several included 3rd party packages
are released under other licenses, as described in the LICENSES directory in
the repo. If you are submitting a patch to the existing codebase, the code will
be licensed under the same license. If you are submitting an entirely new
package, please license it under any compatible FLOSS license. If you are
submitting under a license not already included in the distribution, discuss it
in a GitHub issue first.

GPLv3 is preferred.
