# minimega development container

Use this container for Linux source builds and unit tests when developing on
macOS or Windows. It provides Go 1.24, libpcap
headers, and the Python tooling used by the build scripts. It is a development
environment, not the privileged minimega deployment image under `docker/`.

## Start with VS Code

1. Install Docker Desktop, configured to use Linux containers, and the VS Code
   [Dev Containers extension](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-containers).
2. Open the repository root in VS Code.
3. Run **Dev Containers: Reopen in Container** from the Command Palette.
4. After changing either file in `.devcontainer/`, run
   **Dev Containers: Rebuild Container**.

The repository is bind-mounted into the container, so source edits and generated
files remain on the host.

## Run checks

Open a terminal in the container and initialize the repository environment:

```bash
source scripts/env.bash
go version
```

Run the smallest checks that cover the change:

```bash
./scripts/check.bash
./scripts/test.bash
go test ./pkg/...
git diff --check
```

Use `./scripts/build.bash` or `./scripts/all.bash` when the change requires the
full source build or generated documentation. These scripts create ignored
outputs in the bind-mounted repository; inspect the working tree afterward and
use `./scripts/clean.bash` only when it will not remove wanted work.

The optional
[Dev Container CLI](https://github.com/devcontainers/cli) can run the same
environment without the VS Code UI:

```bash
devcontainer up --workspace-folder .
devcontainer exec --workspace-folder . bash -c 'source scripts/env.bash && ./scripts/test.bash'
```

## Run from the host

`.devcontainer/run.sh` runs a command or the standard checks in this container
without VS Code. It needs only Docker and Git on the host:

```bash
.devcontainer/run.sh                        # standard checks
.devcontainer/run.sh go test ./pkg/minicli  # a program and its arguments
.devcontainer/run.sh './scripts/check.bash && ./scripts/test.bash'
```

With no command, the script builds all packages. It finds the changed Go files
from the merge base with the default branch of `upstream`. Without a usable
`upstream` default branch, it uses `origin`. With neither, it checks only the
uncommitted changes. It runs `gofmt -l` on the changed files, and `go vet` and
`go test -race` on their packages. It skips files in `packages/` and
`testdata/`, and `internal/version/version.go`. If no Go package changed, it
runs `go vet` on all packages and runs no tests. It prints one line for each
check. If a check fails, the exit status is not zero. These checks are not the
same as `scripts/check.bash` and `scripts/test.bash`. Run those scripts before
you open a pull request.

A command runs in the repository directory after `scripts/env.bash`. One
argument is a bash command line. Two or more arguments are a program and its
arguments. If `internal/version/version.go` is missing, the script runs
`scripts/version.bash` first.

The script builds the image on the first run. A changed `Dockerfile` gets a
new image. Use `--rebuild` to build it again. The repository is mounted at its
host path, so file names in the output match the host. A path with whitespace,
or a path that would hide a folder of the image, is mounted at `/src`. The script mounts the
Git directory of a linked worktree read-only. Only Git commands that do not
write work in the container. The Go build and module caches are kept in the
`minimega-dev-cache` Docker volume. On a Linux host with Docker that is not
rootless, a user other than root gets the `minimega-dev-cache-<uid>` volume. Set `MM_CACHE_VOLUME` to use
another volume.

The container is not a security boundary. Code from the checkout runs in it and
can change the repository, including its Git configuration and `run.sh`, and
the cache volume. Later commands on the host and later builds use those files.
Run the script only on code that you trust.

If the container cannot download Go modules, download them on the host and set
`MM_GOMODCACHE` to the host module cache. The script mounts it read-only and
turns off module downloads:

```bash
MM_GOMODCACHE="$(go env GOMODCACHE)" .devcontainer/run.sh
```

## Limitations

Docker Desktop supplies Linux user space, but not a Linux host equivalent for
KVM, host kernel modules, cgroups, network namespaces, or Open vSwitch. Do not
use this container as final validation for privileged runtime or live test
behavior. Use a suitable Linux host, a Linux VM with nested virtualization when
required, or GitHub Actions, and report unverified runtime checks.

Linked Git worktrees may place their common Git directory outside the mounted
workspace. Prefer opening a regular clone. For a worktree created with relative
Git paths, the Dev Container CLI can mount its common directory:

```bash
devcontainer up --workspace-folder . --mount-git-worktree-common-dir
```

If Git still cannot resolve the worktree, use a regular clone or explicitly
mount the common Git directory. Do not rewrite the worktree's `.git` file.
