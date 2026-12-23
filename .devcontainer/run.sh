#!/bin/bash
#
# Run a command, or the standard Linux checks, in the minimega development
# container. Run with --help for the usage. This script must work with the
# bash 3.2 that macOS includes.

set -e
# A CDPATH from the caller would send a relative cd to another folder.
unset CDPATH

usage() {
    cat <<'EOF'
Usage: .devcontainer/run.sh [--rebuild] [--] [command ...]

Run a command in the minimega development container, in the repository
directory, after scripts/env.bash. One argument is a bash command line. Two or
more arguments are a program and its arguments.

With no command, run the standard checks: build all packages, run gofmt -l on
the changed Go files, and run go vet and go test -race on the changed packages.
Files in packages/ and testdata/, and internal/version/version.go, are skipped.
The changes are those since the merge base with the default branch of the
upstream remote, else origin. With neither, only uncommitted changes count.
With no changed package, go vet checks all packages and no tests run. These
checks differ from scripts/check.bash and scripts/test.bash: run those before a
pull request.

The Git folder of a linked worktree is mounted read-only, so only read-only Git
commands work in the container.

The container is not a security boundary. Code from the checkout runs in it and
can change the repository and the cache volume. Run this script only on code
that you trust.

Options:
  --rebuild   build the image again, even when it exists
  -h, --help  show this help

Environment:
  MM_GOMODCACHE    host Go module cache to mount read-only; turns off downloads
  MM_CACHE_VOLUME  Docker volume for the Go caches (default: minimega-dev-cache;
                   minimega-dev-cache-<uid> for a user other than root on a
                   Linux host with Docker that is not rootless)
EOF
}

die() {
    echo "run.sh: $*" >&2
    exit 1
}

# shadows_container_path returns true when a bind mount at path $1 would hide
# a folder that the image needs.
shadows_container_path() {
    case $1 in
        / | /bin | /boot | /dev | /dev/* | /etc | /go | /go/bin | /go/pkg | \
            /go/pkg/mod | /home | /lib | /lib64 | /mm-cache | /mm-cache/* | \
            /opt | /opt/minimega-python | /opt/minimega-python/* | /proc | \
            /proc/* | /root | /run | /sbin | /sys | /sys/* | /tmp | /usr | \
            /usr/local | /usr/local/go | /usr/local/go/* | /var)
            return 0
            ;;
    esac
    return 1
}

# names_checkout returns true when the Git folder $1 names $2 as its checkout:
# as its work tree (a submodule) or as one of its linked worktrees. Code in
# the container can change $2/.git, but not $1.
names_checkout() {
    local f target
    [ ! -L "$2/.git" ] || return 1
    # With sparse-checkout, Git keeps core.worktree in config.worktree.
    for f in "$1/config" "$1/config.worktree"; do
        target=$(git config --file "$f" --get core.worktree 2>/dev/null) || continue
        case $target in
            /*) ;;
            *) target=$1/$target ;;
        esac
        if [ "$target" -ef "$2" ]; then
            return 0
        fi
    done
    for f in "$1"/worktrees/*/gitdir; do
        [ -f "$f" ] || continue
        IFS= read -r target <"$f" || [ -n "$target" ] || continue
        case $target in
            /*) ;;
            *) target=$(dirname "$f")/$target ;;
        esac
        if [ "$target" -ef "$2/.git" ]; then
            return 0
        fi
    done
    return 1
}

# The functions below run inside the container. They are sent to the container
# with declare -f, so they use only their arguments and the MM_* variables.

container_main() {
    local mode=$1
    shift
    cd "$MM_WORKDIR" || exit 1
    if [ -f scripts/env.bash ]; then
        # shellcheck source=/dev/null
        . scripts/env.bash
    fi
    if [ ! -f internal/version/version.go ] && [ -f scripts/version.bash ]; then
        bash scripts/version.bash || exit 1
    fi
    if [ "$mode" = check ]; then
        container_checks "$@"
        exit
    fi
    if [ $# -eq 1 ]; then
        eval "$1"
        exit
    fi
    exec "$@"
}

container_check() {
    local name=$1 out status
    shift
    out=$("$@" 2>&1)
    status=$?
    if [ $status -eq 0 ]; then
        printf 'PASS  %s\n' "$name"
        return 0
    fi
    printf 'FAIL  %s\n' "$name"
    if [ -n "$out" ]; then
        printf '%s\n' "$out"
    fi
    return 1
}

container_gofmt() {
    local out
    out=$(gofmt -l "$@" 2>&1) || {
        printf '%s\n' "$out"
        return 1
    }
    if [ -n "$out" ]; then
        printf 'needs gofmt:\n%s\n' "$out"
        return 1
    fi
}

# container_names prints the import paths $2... relative to module $1.
container_names() {
    local module=$1
    shift
    printf '%s\n' "$@" | sed -e "s|^$module\$|.|" -e "s|^$module/|./|" |
        tr '\n' ' ' | sed 's/ $//'
}

container_checks() {
    local failed=0 module f d p seen files=() dirs=() vet=() test=() names
    module=$(go list -m) || return 1

    container_check "build ./..." go build -buildvcs=false ./... || failed=1

    for f in "$@"; do
        case $f in
            packages/* | testdata/* | */testdata/* | internal/version/version.go)
                continue
                ;;
        esac
        if [ -f "$f" ]; then
            files+=("$f")
        fi
        d=$(dirname "$f")
        if [ "$d" = . ]; then
            p=.
        else
            p=./$d
        fi
        seen=0
        for d in ${dirs[@]+"${dirs[@]}"}; do
            if [ "$d" = "$p" ]; then
                seen=1
            fi
        done
        if [ $seen -eq 0 ] && ls "$p"/*.go >/dev/null 2>&1; then
            dirs+=("$p")
        fi
    done

    if [ ${#dirs[@]} -gt 0 ]; then
        # The live tag selects the KVM tests in tests/live, which go vet
        # can check but go test must not run.
        while IFS= read -r p; do
            [ -n "$p" ] && vet+=("$p")
        done < <(go list -e -tags live \
            -f '{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' \
            "${dirs[@]}")
        while IFS= read -r p; do
            [ -n "$p" ] && test+=("$p")
        done < <(go list -e \
            -f '{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' \
            "${dirs[@]}")
    fi

    if [ ${#files[@]} -gt 0 ]; then
        names="${#files[@]} files"
        if [ ${#files[@]} -eq 1 ]; then
            names="1 file"
        fi
        container_check "gofmt -l: $names" container_gofmt "${files[@]}" ||
            failed=1
    fi

    if [ ${#vet[@]} -eq 0 ]; then
        echo "No changed Go packages: vet all packages, run no tests."
        container_check "go vet ./..." go vet -tags live ./... || failed=1
        return $failed
    fi

    names=$(container_names "$module" "${vet[@]}")
    container_check "go vet: $names" go vet -tags live "${vet[@]}" || failed=1

    if [ ${#test[@]} -gt 0 ]; then
        names=$(container_names "$module" "${test[@]}")
        container_check "go test -race: $names" go test -race "${test[@]}" ||
            failed=1
    fi
    names=$(printf '%s\n' "${vet[@]}" | grep -vxF -f <(printf '%s\n' ${test[@]+"${test[@]}"}))
    if [ -n "$names" ]; then
        # shellcheck disable=SC2086
        printf 'SKIP  go test -race: %s (no files without build tags)\n' \
            "$(container_names "$module" $names)"
    fi
    return $failed
}

rebuild=0
while [ $# -gt 0 ]; do
    case $1 in
        --rebuild)
            rebuild=1
            shift
            ;;
        -h | --help)
            usage
            exit 0
            ;;
        --)
            shift
            break
            ;;
        -*)
            usage >&2
            die "unknown option: $1"
            ;;
        *)
            break
            ;;
    esac
done

command -v docker >/dev/null 2>&1 || die "docker is not installed"
command -v git >/dev/null 2>&1 || die "git is not installed"

# A copy of this script outside a repository uses the repository of the
# current folder.
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
if [ -f "$script_dir/Dockerfile" ] && [ -f "$script_dir/../go.mod" ]; then
    root=$(cd "$script_dir/.." && pwd -P)
else
    root=$(git rev-parse --show-toplevel 2>/dev/null) ||
        die "run this script in a minimega repository"
fi
dockerfile=$root/.devcontainer/Dockerfile
[ -f "$dockerfile" ] || die "$dockerfile does not exist"
# docker build can follow a link to a different file than this script does.
[ ! -L "$dockerfile" ] || die "$dockerfile is a symbolic link"

# docker run -v separates its fields with colons, so a mounted host path
# cannot contain one.
no_colon() {
    case $2 in
        *:*) die "$1 $2 contains a colon, which docker run -v cannot mount" ;;
    esac
}
no_colon "the repository" "$root"

# A linked worktree keeps its Git metadata in the main repository.
common=
if common=$(cd "$root" && git rev-parse --git-common-dir 2>/dev/null); then
    common=$(cd "$root" && cd "$common" && pwd)
    case $common/ in
        "$root"/*) common= ;;
        *) no_colon "the Git folder" "$common" ;;
    esac
fi

if [ -n "$MM_GOMODCACHE" ]; then
    [ -d "$MM_GOMODCACHE" ] || die "MM_GOMODCACHE=$MM_GOMODCACHE is not a folder"
    MM_GOMODCACHE=$(cd "$MM_GOMODCACHE" && pwd -P)
    no_colon MM_GOMODCACHE "$MM_GOMODCACHE"
fi

# A changed Dockerfile gets a new image tag. The tag is a Git blob hash,
# because a branch can make a Dockerfile that has the CRC of a different one.
image=minimega-dev:$(git -C / hash-object --no-filters "$dockerfile") ||
    die "cannot hash $dockerfile"
if [ $rebuild -eq 1 ] || ! docker image inspect "$image" >/dev/null 2>&1; then
    echo "Building $image from $dockerfile" >&2
    # The build context is the repository root, as in devcontainer.json.
    docker build -t "$image" -f "$dockerfile" "$root" >&2 ||
        die "docker build failed"
fi

# Mount the repository at its host path, so that file paths in the output
# match the host. Use /src when that path would hide part of the image, or
# when it has white space, which the scripts in scripts/ do not quote.
workdir=$root
case $root in
    *[[:space:]]*) workdir=/src ;;
esac
if shadows_container_path "$root"; then
    workdir=/src
fi

run_args=(--rm --init -i -w "$workdir" -v "$root:$workdir")
if [ -t 0 ] && [ -t 1 ]; then
    run_args+=(-t)
fi

# Mount the Git metadata of a linked worktree read-only at the same path, so
# that read-only Git commands work in the container.
if [ -n "$common" ]; then
    if shadows_container_path "$common"; then
        echo "run.sh: Git metadata at $common is not mounted" >&2
    elif ! names_checkout "$common" "$root"; then
        echo "run.sh: Git metadata at $common is not mounted: it does not name this checkout" >&2
    else
        run_args+=(-v "$common:$common:ro")
    fi
fi

# On Linux, run as the host user, so that new files belong to that user. The
# cache volume gets its own name for each user. Docker Desktop and rootless
# Docker map root in the container to the host user.
volume=${MM_CACHE_VOLUME:-minimega-dev-cache}
user=0:0
if [ "$(uname -s)" = Linux ] && [ "$(id -u)" != 0 ] &&
    ! docker info -f '{{.SecurityOptions}}' 2>/dev/null | grep -q rootless; then
    user=$(id -u):$(id -g)
    volume=${MM_CACHE_VOLUME:-minimega-dev-cache-$(id -u)}
    # The image gives uid 1000 sudo without a password, which would undo -u.
    run_args+=(-e HOME=/tmp --security-opt no-new-privileges)
    # -u drops the other groups of the user, which can give access to the checkout.
    for group in $(id -G); do
        run_args+=(--group-add "$group")
    done
    if ! docker volume inspect "$volume" >/dev/null 2>&1; then
        docker volume create "$volume" >/dev/null ||
            die "cannot create the Docker volume $volume"
    fi
    # The volume must belong to the host user, also when it existed before:
    # made by hand, by another user, or left by an interrupted run.
    # shellcheck disable=SC2016 # the container shell expands $1
    docker run --rm -u 0:0 -v "$volume:/mm-cache" "$image" sh -c \
        'test "$(stat -c %u:%g /mm-cache)" = "$1" || chown -R "$1" /mm-cache' \
        sh "$user" || die "cannot give the Docker volume $volume to $user"
fi
run_args+=(-u "$user" -v "$volume:/mm-cache" -e GOCACHE=/mm-cache/go-build)

if [ -n "$MM_GOMODCACHE" ]; then
    run_args+=(-v "$MM_GOMODCACHE:/go/pkg/mod:ro" -e GOMODCACHE=/go/pkg/mod
        -e GOPROXY=off -e GOSUMDB=off -e GOTOOLCHAIN=local)
else
    run_args+=(-e GOMODCACHE=/mm-cache/mod)
fi

# The bind mount can have a different owner than the container user, so
# allow Git to use the repository without a change to a Git config file.
run_args+=(-e GIT_CONFIG_COUNT=1 -e GIT_CONFIG_KEY_0=safe.directory
    -e GIT_CONFIG_VALUE_0="$workdir" -e MM_WORKDIR="$workdir")

mode=run
changed=()
if [ $# -eq 0 ]; then
    mode=check
    cd "$root"
    base_ref=
    for remote in upstream origin; do
        git remote get-url "$remote" >/dev/null 2>&1 || continue
        for ref in "$(git symbolic-ref -q --short "refs/remotes/$remote/HEAD")" \
            "$remote/master" "$remote/main"; do
            if [ -n "$ref" ] && git rev-parse -q --verify "$ref^{commit}" >/dev/null; then
                base_ref=$ref
                break 2
            fi
        done
    done
    base=HEAD
    if [ -z "$base_ref" ]; then
        echo "run.sh: no upstream or origin default branch; checking uncommitted changes" >&2
    elif base=$(git merge-base HEAD "$base_ref"); then
        echo "Changes since the merge base with $base_ref ($(git rev-parse --short "$base"))"
    else
        echo "run.sh: no merge base with $base_ref; checking uncommitted changes" >&2
        base=HEAD
    fi
    # Bash ignores a failure in a process substitution, so run Git before the
    # loop. Without renames, a moved file also lists its old package.
    tracked=$(git -c core.quotepath=off diff --no-renames --name-only "$base" -- '*.go') &&
        untracked=$(git -c core.quotepath=off ls-files --others --exclude-standard -- '*.go') ||
        die "cannot list the changed Go files"
    while IFS= read -r f; do
        [ -z "$f" ] || changed+=("$f")
    done < <(printf '%s\n' "$tracked" "$untracked" | sort -u)
    set -- ${changed[@]+"${changed[@]}"}
fi

docker run "${run_args[@]}" "$image" bash -lc \
    "$(declare -f container_main container_check container_gofmt container_names \
        container_checks)
container_main \"\$@\"" run.sh "$mode" "$@"
