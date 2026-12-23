---
description: Development practices for minimega contributors, which cover design discussions, code style, tests, documentation, and licenses.
---

# Contributing and Development Guide

<a id="TOC_1."></a>

## Contributing code

minimega is an open source project and we welcome contributions from the
community.

The
[contributing guide](https://github.com/sandia-minimega/minimega/blob/master/.github/CONTRIBUTING.md)
in the repository is the authority for how to submit a change: forks, branch
names, commit messages, the checks to run, and pull requests. This article adds
development practices that the guide does not cover.

<a id="TOC_2."></a>

## Discuss your design

New ideas and better solutions to existing code are always welcome. Open a
GitHub issue before implementing a non-trivial change so the design and approach
can be discussed.

<a id="TOC_3."></a>

## Development style

minimega follows the formatting style enforced by the Go language
specification, and *generally* follows the programming style used by core Go
developers. There are exceptions, particularly in the few C files in the
codebase.

Unless the development in question is aimed at reformatting a piece of the
codebase, you should adhere to the style in that particular section of code.

The articles under `Development` in the navigation cover locking, namespaces,
naming, status updates, dependencies, and releases.

<a id="TOC_4."></a>

## Tests

Add unit tests using Go's unit test framework whenever possible. Run
`./scripts/check.bash` and `./scripts/test.bash` before you open a pull
request. If your change applies to Windows binaries (`protonuke`, `miniccc`),
make sure it works on Windows as well.

Write runtime tests using [minitest](minitest.md).

<a id="TOC_5."></a>

## Documentation

Always include updates and additions to the documents, API help, and tutorials
(when appropriate) in your change.

Documentation is built with [Zensical](https://zensical.org/). The build needs
Python 3.11 or later. Build and preview it locally with:

```bash
python3 -m pip install -r doc/requirements.txt
./scripts/zensical_build.py serve
```

Use `./scripts/zensical_build.py build --strict` to run Zensical's strict link and anchor
validation without starting a preview server. This command needs `pngquant` to
optimize the images. Building generated API
documentation requires Linux and the native minimega build dependencies.

The
[Docs workflow](https://github.com/sandia-minimega/minimega/blob/master/.github/workflows/docs.yml)
validates pull requests and deploys `master` through GitHub Pages. Repository
administrators must select **GitHub Actions** as the Pages source in repository
settings. The workflow also checks external links on each push to `master`, each
week, and on a manual run.

<a id="TOC_6."></a>

## Copyright

minimega is released under the GNU GPLv3. Several included 3rd party packages
are released under other licenses, as described in the LICENSES directory in
the repo. If you are submitting a patch to the existing codebase, the code will
be licensed under the same license. If you are submitting an entirely new
package, please license it under any compatible FLOSS license. If you are
submitting under a license not already included in the distribution, discuss it
in a GitHub issue first.

GPLv3 is preferred.
