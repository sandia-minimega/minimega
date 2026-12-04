# minimega configuration

`minimega -h` is the authority for flag names and defaults.

## Contents

- [Where startup values come from](#where-startup-values-come-from)
- [Flags](#flags)
- [Environment variables](#environment-variables)
- [Docker container](#docker-container)
- [systemd service](#systemd-service)

## Where startup values come from

minimega reads no YAML, JSON, TOML, or dotenv configuration file. Each startup
value is the first of these that is set:

1. a command-line flag (when a flag repeats, the last one wins)
2. an `MM_*` environment variable of the process
3. the default in the binary

The Docker image and the systemd unit only turn their own files into flags
(see below), and their defaults differ from the defaults in the binary.

The server ignores arguments that are not flags: no command file runs at
startup, although the usage line shows `[file]...`. Run one after startup with
`minimega -e read <file>`.

## Flags

| Purpose | Flags |
|---|---|
| Runtime state | `-base`, `-filepath`, `-cgroup` |
| Mesh and VLANs | `-context`, `-degree`, `-msa`, `-broadcast`, `-port`, `-vlanrange`, `-headnode` |
| Lifecycle | `-nostdin`, `-force`, `-recover`, `-panic`, `-hashfiles`, `-abssnapshot` |
| Logging | `-level`, `-logfile`, `-v`, `-verbose` |
| Client modes | `-e`, `-attach`, `-namespace`, `-pipe`, `-version`, `-cli`, `-completion` |

- Flags use Go syntax: `-name=value` always works, `-name value` works for
  flags that are not boolean, and a boolean is `-flag` or `-flag=false`.
- Flag parsing stops at the first argument that is not a flag. So `-base` and
  `-namespace` go before `-e`.
- When `-base` changes and `-filepath` is still `/tmp/minimega/files`, the file
  path becomes `<base>/files`. A `MM_FILEPATH` value counts as `-filepath`.
- `-recover=true` runs recovery with or without `-force`. A `-h` text that
  says "only if -force is not set" is wrong.
- `-degree 0` stops this node from soliciting peers. It still joins when other
  nodes solicit.
- `minimega -cli` prints the runtime commands as JSON. `minimega -completion
  bash` (or `zsh`, `fish`) prints a completion script.

## Environment variables

These set the default of the flag with the same purpose: `MM_BASE`,
`MM_FILEPATH`, `MM_CGROUP`, `MM_CONTEXT`, `MM_DEGREE`, `MM_MSA`,
`MM_BROADCAST`, `MM_PORT`, `MM_VLANRANGE`, `MM_FORCE`, `MM_RECOVER`,
`MM_PANIC`, `MM_ABSSNAPSHOT`, `MM_LOGLEVEL`, `MM_LOGFILE`, and `MM_DAEMON`
(`-nostdin`).

- They apply to the server and to the `-e`, `-attach`, and `-pipe` clients.
- When a client has no `-base` and no `MM_BASE`, it also reads `MM_BASE` from
  `/etc/minimega/minimega.conf`. It reads nothing else from that file.
- Runtime commands expand `$NAME` and `${NAME}` from the environment of the
  daemon. The runtime command `.env` shows and changes that environment for
  the life of the process; it does not read a file.

## Docker container

minimega and miniweb have separate images and containers. The minimega image
starts Open vSwitch, then runs minimega with `-nostdin`. The miniweb image runs
only miniweb. The images make the flags from these variables:

- `MM_BASE`, `MM_FILEPATH`, `MM_BROADCAST`, `MM_VLANRANGE`, `MM_PORT`,
  `MM_DEGREE`, `MM_CONTEXT`, `MM_LOGLEVEL`, `MM_LOGFILE`, `MM_FORCE`,
  `MM_RECOVER`, `MM_CGROUP`, and `MM_ABSSNAPSHOT`. `MM_MSA` and `MM_PANIC`
  also work, because the binary reads them itself.
- `MM_APPEND` adds flags that have no variable, such as `-hashfiles` or
  `-headnode=<node>`. It is split on spaces and comes last, so a flag in it
  replaces the same flag from a variable.
- `MINIWEB_ROOT`, `MINIWEB_HOST`, `MINIWEB_PORT`, `MINIWEB_BASE`,
  `MINIWEB_LOGLEVEL`, `MINIWEB_LOGFILE`, `MINIWEB_NAMESPACE`,
  `MINIWEB_PASSWORDS`, `MINIWEB_CERT`, `MINIWEB_KEY`, and `MINIWEB_CONSOLE`
  configure miniweb. `MINIWEB_APPEND` adds miniweb flags and is split on
  spaces. miniweb exits when a word of the value is neither a flag nor the
  value of a flag, for example when the value keeps its quotes.
- The minimega image of release 3.4.0 and earlier runs miniweb itself, and
  those releases have no miniweb image. That image ignores the `MINIWEB_*`
  variables other than `MINIWEB_ROOT`, `MINIWEB_HOST`, and `MINIWEB_PORT`.
- `OVS_APPEND` adds `ovs-ctl start` arguments. `OVS_HOST_IFACE` is
  `<bridge>:<port>[,<port>...]`.

Set them with Docker `-e`, with Compose `environment` or `env_file`, or in a
file mounted at `/etc/default/minimega` in each container that uses it. For
each variable the order is: a container environment value that is not empty,
then the file, then the image default. The file holds plain `KEY=value` lines;
only surrounding double quotes are removed. Of the `MM_*` and `OVS_*` values,
only `MM_APPEND` and `OVS_APPEND` can contain spaces, and none can contain
shell characters.

- **The image defaults are not the binary defaults**: `MM_DEGREE=1`,
  `MM_LOGLEVEL=info`, `MM_LOGFILE=/var/log/minimega.log`, and `MM_FORCE=true`.
- **A base set only in `/etc/default/minimega` breaks `mm`.** `docker exec
  minimega mm ...` and the Compose health check
  (`minimega -e .record false version`) read `MM_BASE` from the container
  environment, not from that file. Set `MM_BASE` in the
  container environment, or pass `mm -base=<path> ...` and change the health
  check. Also set `MINIWEB_BASE` to the same path, and change the
  `/tmp/minimega` volume in the Compose file when the host or miniweb needs the
  socket or the files.
- **miniweb runs in the network namespace of the minimega container.** With
  `docker run -p`, the minimega container publishes `MINIWEB_PORT`, and the
  miniweb container publishes no ports. A change to `MM_PORT` or `MINIWEB_PORT`
  needs the same change to the published ports. The Compose file uses the host
  network and publishes no ports.
- **Restart miniweb after the minimega container restarts**, unless minimega
  uses the host network, as in the Compose file. Until then, miniweb stays in
  the old network namespace, and the published port does not answer.
- `MINIWEB_CONSOLE=/console-attach.sh` turns on the web console: a full
  minimega command line for anyone who can reach miniweb. The Compose file sets
  it. Set `MINIWEB_PASSWORDS` with it.
- A command after the image name replaces the startup script of that image, so
  Open vSwitch and minimega, or miniweb, do not start.

The deployment guide is `docker/README.md` in the minimega repository.

## systemd service

The packaged unit reads `/etc/minimega/minimega.conf` and puts its `MM_*`
values into fixed `ExecStart` flags.

- Keep the file to plain `KEY=value` lines, and restart the service after a
  change. Check `readlink -f /etc/minimega/minimega.conf` first: a package can
  link the file into `/opt/minimega`.
- `MM_APPEND` does nothing here. For a flag that has no variable, such as
  `-hashfiles`, add a drop-in with `systemctl edit minimega`. It needs an
  empty `ExecStart=` line, then the full `ExecStart=` line from
  `systemctl cat minimega` with the flag added. Then run
  `systemctl daemon-reload` and restart the service.
- Stop the service with `systemctl stop minimega`. After the runtime command
  `quit`, systemd starts minimega again (`Restart=on-success`).
