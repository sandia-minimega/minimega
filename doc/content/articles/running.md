---
description: Start the minimega daemon as a service or by hand, set its flags, attach to it, recover from a crash, configure logging, and stop it.
status: new
---

# Running minimega

The minimega daemon runs as a systemd service or by hand. Its startup flags,
and the `MM_*` variables that set the defaults of the flags, are the same in
both cases. This page assumes that minimega is [installed](installing.md). If
you run the container image instead, [Running in Docker](docker.md) explains
how the same settings reach it there.

## Two ways to run it

minimega is a single process. It is the server. If it has a terminal, it is also
the command prompt. If you start minimega with no flags, it prints the copyright
banner, checks its external dependencies, and gives you a prompt.

When that prompt reaches end of file, minimega exits, so you cannot put it in
the background. With `-nostdin`, minimega becomes a daemon that you reach
through its command socket. The packaged systemd unit starts the daemon in this
mode for you.

## As a service

The packages install `misc/daemon/minimega.service` and `minimega.conf` under
`/opt/minimega/misc/daemon/`, put the unit into `/usr/lib/systemd/system/`, and
link `minimega.conf` to `/etc/minimega/minimega.conf` (see
[Installing minimega](installing.md)).

```bash
sudo systemctl enable --now minimega     # start now and at boot
sudo systemctl status minimega
sudo systemctl restart minimega          # after editing minimega.conf
sudo systemctl stop minimega
```

The unit reads `/etc/minimega/minimega.conf` with `EnvironmentFile=` and passes
the variables to explicit flags on the `ExecStart` line, so that file is the
only place where you change how the service starts. The file is a symlink into
`/opt/minimega`, and `readlink -f /etc/minimega/minimega.conf` shows which file
you edit. Use only plain `KEY=value` lines in it.

| Variable | Flag | Value in the shipped file | Meaning |
|---|---|---|---|
| `MM_BASE` | `-base` | `/tmp/minimega` | base directory for state and the command socket |
| `MM_FILEPATH` | `-filepath` | `/tmp/minimega/files` | directory served by the file API |
| `MM_DAEMON` | `-nostdin` | `true` | run without a terminal |
| `MM_FORCE` | `-force` | `true` | if a stale socket exists, start anyway |
| `MM_RECOVER` | `-recover` | `false` | adopt VMs from a previous instance |
| `MM_DEGREE` | `-degree` | `0` | number of mesh peers to look for |
| `MM_MSA` | `-msa` | `10` | mesh state announcement period, in seconds |
| `MM_CONTEXT` | `-context` | `minimega` | mesh discovery context |
| `MM_PORT` | `-port` | `9000` | mesh TCP and UDP port |
| `MM_BROADCAST` | `-broadcast` | `255.255.255.255` | mesh discovery broadcast address |
| `MM_VLANRANGE` | `-vlanrange` | `101-4096` | VLANs handed out to namespaces |
| `MM_LOGLEVEL` | `-level` | `error` | log level |
| `MM_LOGFILE` | `-logfile` | `/var/log/minimega.log` | log file |
| `MM_CGROUP` | `-cgroup` | `/sys/fs/cgroup` | cgroup mount for containers and, on cgroup v2, for Firecracker VMs |
| `MM_PANIC` | `-panic` | `false` | panic on SIGINT or SIGTERM to dump stack traces |
| `MM_ABSSNAPSHOT` | `-abssnapshot` | `false` | absolute backing-file paths in snapshots |
| `MM_FIRECRACKER_DIR` | `-firecracker-dir` | `/var/lib/minimega/firecracker` | jails, instance directories and image cache of Firecracker VMs |
| `MM_FIRECRACKER_UID_BASE` | `-firecracker-uid-base` | `2000000000` | first uid and gid of the Firecracker processes |
| `MM_FIRECRACKER_LAUNCH_PARALLEL` | `-firecracker-launch-parallel` | `0` | Firecracker VMs that prepare at the same time |
| `MM_FIRECRACKER_START_PARALLEL` | `-firecracker-start-parallel` | `0` | Firecracker VMs that boot at the same time |

The `ExecStart` line has no flag for the four `MM_FIRECRACKER_*` variables. The
daemon reads them from its environment.

Only the legacy init script uses `MINIMEGA_DIR` from the same file.

!!! note "Changed in 3.3"
    In 3.3, the file lost the old names `MM_RUN_PATH`, `MM_MESH_DEGREE`,
    `MM_LOG_LEVEL`, and `MM_LOG_FILE`. Use `MM_BASE`, `MM_DEGREE`,
    `MM_LOGLEVEL`, and `MM_LOGFILE`.

The daemon also reads the same `MM_*` names from its own environment. If you
export them before you run `minimega`, the effect is the same as the file. A
flag on the command line overrides an `MM_*` variable in the process
environment, which overrides the compiled-in default. If neither `-base` nor
`MM_BASE` is set, the client modes (`-e`, `-attach`, `-pipe`) also read
`MM_BASE` from `/etc/minimega/minimega.conf`, so they find a daemon that runs
from a non-default base directory.

The unit also does the following:

- `Restart=on-success`: systemd restarts the daemon after a clean exit, which
  includes `quit`, but not after a crash (non-zero exit). See
  [Stopping](#stopping).
- `KillMode=control-group` and `TimeoutStopSec=5`: `systemctl stop` sends
  SIGTERM, and minimega tears down its VMs, taps and dnsmasq instances. Five
  seconds later, systemd kills anything that is still alive in the cgroup.
- `Delegate=yes`: on cgroup v2, minimega creates the cgroups of containers and
  Firecracker VMs below the cgroup of the service, so systemd stops them with the
  service, also after a crash. See [VM types](vmtypes.md#cgroup-v2).
- `LimitNOFILE=1024000`, `LimitNPROC=4096000` and `TasksMax=infinity`: raised
  limits, so that a host with hundreds of VMs does not run out of file
  descriptors or processes. If you start minimega by hand, set the same limits
  with `ulimit -n` and `ulimit -u`.
- `Wants=openvswitch-switch.service`: pulls in Open vSwitch on Debian and
  Ubuntu. On RHEL, the unit is named `openvswitch.service`, and you must enable
  it yourself.
- After start, the unit gives the base directory and the command socket to the
  `minimega` group (`chgrp -R minimega`, `chmod g=u`, `g+s`), so any user in
  that group can run `minimega -attach` or `minimega -e ...` without root. To
  join the group, run `sudo usermod -aG minimega "$USER"` and log in again.

    !!! warning "The minimega group gives root"
        Membership in the `minimega` group gives root on the host (see
        [Security considerations](security.md)).

`misc/daemon/minimega.init` is a SysV-style script for hosts without systemd.
`sudo /opt/minimega/misc/daemon/minimega.init install` links the script into
`/etc/init.d/minimega`. The script reads the same `minimega.conf` and accepts
`start`, `stop`, `restart`, `status` and `uninstall`.

## By hand

```bash
sudo minimega                     # interactive, prompt in this terminal
sudo minimega -nostdin &          # daemon, reach it with -attach or -e
sudo minimega -base /srv/minimega -level info -logfile /var/log/minimega.log -nostdin &
```

Flags use Go syntax. `-name=value` works everywhere, and `-name value` works for
non-boolean flags. Booleans are `-flag` or `-flag=false`. Parsing stops at the
first argument that is not a flag, so put flags before the command that follows
`-e`. On a normal start, minimega ignores anything after the flags, and there is
no startup command file. To run a script at startup, start the daemon and then
run `minimega -e read /path/to/script.mm` (see
[Command line and scripting](cli.md)).

### Every flag

| Flag | Default | Meaning |
|---|---|---|
| `-base` | `/tmp/minimega` | base directory for state and the command socket |
| `-filepath` | `/tmp/minimega/files` | directory to serve files from. If you change only `-base`, the default becomes `<base>/files` |
| `-nostdin` | `false` | do not read stdin, so the process can run in the background |
| `-force` | `false` | if `<base>/minimega` exists, run anyway and remove the stale socket |
| `-recover` | `false` | adopt VMs and taps that a previous instance left |
| `-degree` | `0` | number of mesh connections to maintain. `0` disables discovery |
| `-context` | `minimega` | discovery context. Only nodes with the same context connect |
| `-port` | `9000` | mesh port (TCP for connections, UDP for discovery) |
| `-broadcast` | `255.255.255.255` | broadcast address for discovery |
| `-msa` | `10` | mesh state announcement period in seconds |
| `-headnode` | | mesh node to send all logs to and fetch all files from |
| `-vlanrange` | `101-4096` | VLAN range allocated to namespaces |
| `-cgroup` | `/sys/fs/cgroup` | cgroup mount used for containers and, on cgroup v2, for Firecracker VMs |
| `-hashfiles` | `false` | hash files served by the file API |
| `-abssnapshot` | `false` | write absolute paths to backing images into snapshots |
| `-firecracker-dir` | `/var/lib/minimega/firecracker` | directory for the jails, instance directories and image cache of [Firecracker VMs](firecracker.md#the-firecracker-directory) |
| `-firecracker-uid-base` | `2000000000` | first uid and gid of the Firecracker processes. Each VM uses the base plus its VM ID |
| `-firecracker-launch-parallel` | `0` | maximum number of Firecracker VMs that prepare at the same time. `0` is the number of CPUs |
| `-firecracker-start-parallel` | `0` | maximum number of Firecracker VMs that boot at the same time. `0` is the number of CPUs |
| `-panic` | `false` | panic on SIGINT (Ctrl-C) or SIGTERM, for stack traces |
| `-level` | `error` | log level: `debug`, `info`, `warn`, `error`, `fatal` |
| `-logfile` | | file to log to. minimega creates the parent directories |
| `-v`, `-verbose` | `true` | log to stderr |
| `-e` | | run the rest of the command line on the running daemon and exit |
| `-attach` | | attach this terminal's prompt to the running daemon |
| `-namespace` | | prepend `namespace <name>` to every `-e` or `-attach` command |
| `-pipe` | | connect stdin and stdout to a named plumbing pipe |
| `-version` | | print the version and exit |
| `-cli` | | validate the command set, print it as JSON and exit |
| `-completion` | | print a completion script for `bash`, `zsh` or `fish` and exit |
| `-suggest` | | print completions for a partial command and exit (used by the completion scripts) |

`minimega -h` prints the same list with the compiled defaults, and
[`args`](../reference/minimega.md#args) at the prompt prints the values that the
running daemon uses.

The mesh flags (`-degree`, `-context`, `-port`, `-broadcast`, `-msa`,
`-headnode`) matter only on a cluster, where several hosts run minimega
together. [Cluster setup](cluster.md) explains them and the `deploy` command,
which copies the binary to other nodes and starts it there with the same flags
plus `-nostdin` and `-headnode=<this host>`.

## The base directory

minimega keeps everything that it knows about the running experiment under
`-base`:

| Entry | Contents |
|---|---|
| `minimega` | the command socket, a UNIX domain socket used by `-attach`, `-e`, miniweb and the Python bindings |
| `minimega.pid` | the daemon's PID |
| `files/` | the directory of the file API (`-filepath`). Relative image paths in `vm config` resolve here |
| `<id>/` | one directory per VM. It holds the configuration, name, state, taps, snapshot disks and QEMU sockets of the VM |
| `namespaces/<name>/<uuid>` | symlinks from each namespace to its VMs' directories |
| `bridges`, `taps`, `vlans` | bookkeeping for bridges, host taps and VLAN allocations |

Two daemons cannot share a base directory. If the socket exists, a second start
with the same `-base` exits with `minimega appears to already be running,
override with -force`. Check that the old instance is gone, then pass `-force`,
which removes the stale socket. Two daemons on one host also need different
`-firecracker-dir` and `-firecracker-uid-base` values (see
[Firecracker VMs](firecracker.md#startup-flags)).

!!! warning
    Do not delete the base directory to remove the socket, because `files/` is
    in it by default.

The snapshot disks of VMs in snapshot mode are under `<base>/<id>/`. If `/tmp`
is a tmpfs, move `-base` to a real filesystem for large experiments.

## Talking to a running daemon

```bash
sudo minimega -attach                 # prompt on the running daemon
sudo minimega -e vm info              # run one command, print, exit
sudo minimega -e .columns name,state vm info
sudo minimega -namespace lab -e vm info
sudo minimega -base /srv/minimega -e host
```

`-attach` and `-e` both connect to `<base>/minimega`. Pass the same `-base` that
the daemon uses, or rely on `MM_BASE` in `/etc/minimega/minimega.conf`. An
attached prompt looks like `minimega:/tmp/minimega/minimega$` and warns you
that `quit` stops the daemon. To leave the prompt and keep the daemon running,
type `disconnect` or press Ctrl-D. `-e` prints the rendered response on stdout
and any error on stderr, which is what shell scripts need.

`-pipe <name>` connects stdin and stdout to a named pipe in the plumbing system
of the daemon, so a host process can take part in a pipeline (see
[Plumbing (pipes)](plumbing.md)).

## Recovering from a previous instance

If the base directory is left over from a crash and you want a clean slate,
start with `-force`. minimega then removes the stale socket and ignores the old
state, except that each start of minimega does the following:

- It kills and removes the Firecracker VMs that the previous daemon left.
- It removes the Open vSwitch ports of VM taps that no longer exist.
- It gives new VMs IDs above the highest numeric entry in the base directory.

If the previous daemon died but its QEMU
processes still run and you want them back, start with `-recover` instead. After
the mesh comes up, recovery does the following:

- It reloads the VLAN allocations and host taps recorded under the base
  directory.
- For each VM under `<base>/namespaces/<namespace>/<uuid>`, it reads the saved
  configuration, name and taps.
- It looks for a `qemu-system-*` process with matching `-name` and `-uuid`
  arguments, adopts that process, and restores the state of the VM. A VM whose
  process is gone comes back as `QUIT`.
- It reattaches the taps and bonds of the VM to their bridges.

Recovery handles only KVM VMs. It skips Android VMs with a warning and does not
adopt containers. The startup cleanup kills and removes Firecracker VMs before
recovery. When the previous daemon had a different `-firecracker-dir`, recovery
skips its Firecracker VMs with a warning.

The daemon attempts recovery whenever `-recover` is set, with or without
`-force`. Both flags remove a stale socket, and `-force -recover` then adopts
what it finds.

!!! warning
    Do not enable `MM_RECOVER` permanently in `minimega.conf`. If the saved
    state is inconsistent, recovery fails the start.

## Shell completion

```bash
minimega -completion bash | sudo tee /usr/share/bash-completion/completions/minimega >/dev/null
minimega -completion zsh  | sudo tee /usr/share/zsh/site-functions/_minimega >/dev/null
minimega -completion fish | sudo tee /usr/share/fish/vendor_completions.d/minimega.fish >/dev/null
```

The packages and the Docker image already install the bash script. The scripts
complete flags and, after `-e`, the minimega commands themselves, for which
they call `minimega -suggest` against the running daemon. For example,
`minimega -e vm sta` plus Tab gives `minimega -e vm start`. For the current
shell only, run `source <(minimega -completion bash)`.

## Logging

At startup, `-level`, `-logfile` and `-v` set the level, an optional log file
and whether messages also go to stderr. At the prompt, the
[`log` commands](../reference/minimega.md#log-level) change the same things
without a restart:

```minimega
log level debug
log file /var/log/minimega-debug.log
log stderr false
log filter meshage
log ring 500
log syslog remote udp loghost:514
clear log filter
```

`log level` alone prints the current level. `log file` alone prints the file
that you set at the prompt, but nothing for a file that `-logfile` set.
`log filter <text>` drops every message that contains the text.
`log ring <size>` keeps the last messages in memory, and `log ring` with no
size prints them, which is useful on a daemon that has no log file.

`log mesh <node>` forwards logs to another node in the cluster (the `-headnode`
flag sets this at startup). `clear log` turns off the file, stderr, mesh, and
syslog outputs, including those that the startup flags set, and resets the
level to the startup value. `clear log file`, `clear log stderr`, and the other
forms act on one setting. Of these, only `clear log level` returns to the
startup value.

Under systemd, the log file is `/var/log/minimega.log`, and stderr output goes
to the journal (`journalctl -u minimega`). If something does not work as you
expect, set `MM_LOGLEVEL="info"` first.

## Stopping

To stop the daemon, use `quit` at the prompt or `minimega -e quit`. When you are
attached, enter `quit` twice. `quit 30` stops the daemon after thirty seconds,
which is useful to tell a whole mesh to exit. Ctrl-C on an interactive instance
and SIGTERM do the same.

Shutdown destroys every namespace: it kills all VMs, stops every dnsmasq
instance, and removes host taps and the bridges that minimega created. It also
removes the socket and PID file.

Under systemd, `quit` is a clean exit, so `Restart=on-success` starts a new
daemon. To keep the daemon down, use `systemctl stop minimega`.

If a daemon crashes and leaves VMs, taps or bridges behind, start a new daemon
with `-force` and run [`nuke`](../reference/minimega.md#nuke). `nuke` kills the
QEMU and dnsmasq processes recorded under the base directory, any containers,
and the Firecracker VMs of this instance, and deletes every `mega_tap*`
interface on the host. It removes the bridges that minimega created (not ones
that existed before it started). Then it deletes the whole base directory and
exits. It keeps the image cache in `-firecracker-dir`.

!!! warning
    At its default location, `files/` is in the base directory, so `nuke` also
    deletes your images.

`clear all` is the gentler option for a daemon that is still healthy. It runs a
fixed list of commands (`clear deploy flags`, `dnsmasq kill all`,
`clear namespace all`, `clear vlans all`, `clear plumb`, `clear pipe` and
`clear history`) and leaves the process running.

## See also

- [Command line and scripting](cli.md)
- [Running in Docker](docker.md)
- [Cluster setup](cluster.md)
- [Namespaces](namespaces.md)
- [Security considerations](security.md)
- Reference:
    - [Host and other commands](../reference/minimega.md#host-and-other-commands)
