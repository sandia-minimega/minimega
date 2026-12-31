# minimega Docker

## Install Docker

Follow the official installation instructions:
[Install Docker Engine](https://docs.docker.com/engine/install/)

> [!TIP]
> For development purposes, it may be helpful to add your user to the `docker`
> group: `sudo usermod -aG docker $USER`

## Start the minimega Docker container

> [!NOTE]
> The additional privileges and system mounts (e.g. /dev) are required for the
> openvswitch process to run inside the container and to allow minimega to
> perform file injections.

> [!WARNING]
> If the `deploy launch` minimega command is used to initialize a multi-node
> minimega cluster, then a directory containing SSH keys will likely need to be
> mounted as a volume as well (and can be read-only). An example would be
> `-v /root/.ssh:/root/.ssh:ro`.

```bash
docker run -d \
  --name minimega \
  --hostname minimega \
  --privileged \
  -p 9000:9000/udp \
  -p 9001:9001 \
  -v /dev:/dev \
  -v /lib/modules:/lib/modules:ro \
  -v /var/log/minimega:/var/log/minimega \
  -v /tmp/minimega:/tmp/minimega \
  -e MM_LOGFILE=/var/log/minimega/minimega.log \
  --health-cmd "mm version" \
  ghcr.io/sandia-minimega/minimega:latest
```

This command uses the image of the latest release. To use an image that you
[built yourself](#build-the-minimega-docker-image), replace the last line with
`minimega`.

With `docker run`, the container runs the `start-minimega.sh` script as PID 1,
which takes care of starting openvswitch, miniweb (unless
`MINIWEB_ENABLED=false`), and finally minimega. With the
[Compose file](#using-docker-compose), an init process is PID 1 and starts the
script. On container stop, the script forwards the shutdown signal to minimega
and removes stale PID/socket state. This means the minimega logs will be
available in the container logs via Docker (`docker logs minimega`).

The image includes the documentation in `/opt/minimega/docs`. With the default
`MINIWEB_ROOT`, miniweb also serves it at
[http://localhost:9001/docs/](http://localhost:9001/docs/).

## Using Docker Compose

If you followed the
[Docker installation instructions](https://docs.docker.com/engine/install/),
then `docker compose` should already be installed. Verify this by running
`docker compose version`. If it's not, then install it using the command:
`sudo apt install docker-compose-plugin`

Start the minimega Docker container with Docker Compose:

```bash
cd docker/
docker compose up -d
docker compose logs -f  # CTRL+C to stop following logs
```

The Compose file uses the image of the latest release,
`ghcr.io/sandia-minimega/minimega:latest`, so you do not have to build an
image. To update to a newer release, run `docker compose pull` and then
`docker compose up -d` again.

To use a different image, set the `MINIMEGA_IMAGE` environment variable. For
example, to use the latest build of the `master` branch:

```bash
MINIMEGA_IMAGE=ghcr.io/sandia-minimega/minimega:master docker compose up -d
```

To build the image from your checkout and use it, add `--build`:

```bash
MINIMEGA_IMAGE=minimega docker compose up -d --build
```

`MINIMEGA_IMAGE` gives the name of the image that Compose builds. Without it,
the build gets the name of the release image, and Compose uses the build in
place of the release until you run `docker compose pull`. Compose also builds
the image when it is not on the host and Compose cannot pull it.

The build downloads the base images, apt and Python packages, Go modules, and
[Firecracker](#firecracker-vms). On a closed network, it needs mirrors of them.

> [!IMPORTANT]
> The Compose file of release 3.4.0 and earlier built the image and named it
> `minimega`. The default is now `ghcr.io/sandia-minimega/minimega:latest`. If
> a script uses the name `minimega`, set `MINIMEGA_IMAGE=minimega` as above.
> The Compose project also has a new name, so remove the container of the old
> file before you start the new one:
> `docker stop minimega && docker rm minimega`.

The `latest` tag moves to each new release. For a deployment that must not
change, set `MINIMEGA_IMAGE` to a release tag, for example
`ghcr.io/sandia-minimega/minimega:3.4.0`. When you change the tag, keep the
previous value so that you can go back to it.

The Compose file uses the host network (`network_mode: host`) and publishes no
ports. minimega and miniweb listen on the host, and the bridges and taps of
minimega are on the host too. The container also has the host name of the
machine, so each node of a cluster has a different name.

The Compose file sets `MM_LOGFILE`, so the minimega log is in
`/var/log/minimega/minimega.log` on the host.

## Build the minimega Docker image

> [!IMPORTANT]
> The docker image needs to be built from the base directory of the minimega
> repository.

```bash
docker build -t minimega -f docker/Dockerfile .

# Ensure the build was successful
docker run --rm -it minimega /opt/minimega/bin/minimega -version
```

## Firecracker VMs

The image ships with Firecracker and its jailer (v1.17.0) and the tools that
[Firecracker VMs](../doc/content/articles/firecracker.md) need at run time.
Images of release 3.4.0 and earlier do not include Firecracker.

The build downloads the Firecracker release from `github.com` and checks the
tarball against the `FIRECRACKER_SHA256` build argument, or against the
`.sha256.txt` file of the release if that argument is empty. For a different
version, set `FIRECRACKER_VERSION` and `FIRECRACKER_SHA256` together. An empty
`FIRECRACKER_VERSION` builds the image without Firecracker:

```bash
docker build --build-arg FIRECRACKER_VERSION= -t minimega -f docker/Dockerfile .
```

### Start the container for many Firecracker VMs

```bash
docker run -d \
  --name minimega \
  --hostname minimega \
  --privileged \
  --network host \
  --ulimit nofile=1048576:1048576 \
  -v /dev:/dev \
  -v /lib/modules:/lib/modules:ro \
  -v /var/log/minimega:/var/log/minimega \
  -v /tmp/minimega:/tmp/minimega \
  -v /var/lib/minimega:/var/lib/minimega \
  -e MM_LOGFILE=/var/log/minimega/minimega.log \
  -e MM_FILEPATH=/var/lib/minimega/files \
  --health-cmd "mm version" \
  ghcr.io/sandia-minimega/minimega:latest
```

- Put the images (`MM_FILEPATH`) and the Firecracker directory
  (`MM_FIRECRACKER_DIR`, default `/var/lib/minimega/firecracker`) on one bind
  mount. minimega hard-links disk images into each jail when it can, and a hard
  link cannot cross mounts. The bind mount also keeps the disk writes of the
  VMs out of the overlay2 storage driver.
- Raise the open file limit. minimega uses several file descriptors for each
  Firecracker VM, so 10,000 VMs need more than 50,000, and Docker Engine 29
  sets a limit of 1024 in containers. `start-minimega.sh` raises the soft limit
  to the hard limit and warns if the result is below 100000.
- Do not set `--pids-limit`, because each VM adds processes and threads, and do
  not set `--memory` below the total memory of all the VMs.

The [Compose file](#using-docker-compose) already sets the open file limit,
bind-mounts `/var/lib/minimega/firecracker`, and uses host networking.

On a cgroup v2 host, the cgroups of Firecracker VMs go below the cgroup of the
Docker container, which `start-minimega.sh` sets up as described under
[Linux containers](#linux-containers).

## OOM killer

`start-minimega.sh` sets `oom_score_adj` to -1000 for the Open vSwitch
daemons, so the OOM killer leaves them alone. Set `MM_OOM_SCORE_ADJ=-1000` to
protect minimega the same way.

> [!CAUTION]
> The VMs that minimega starts inherit its `oom_score_adj`, so with -1000 the
> OOM killer cannot stop them either. Firecracker VMs are the exception and
> always get 0.

## Docker daemon

A restart of the Docker daemon normally stops every container, and all of your
VMs with it. To keep the containers running through a restart, add
`"live-restore": true` to `/etc/docker/daemon.json` and run
`sudo systemctl reload docker`:

```json
{
  "live-restore": true
}
```

An automatic upgrade of the Docker packages can restart the Docker daemon and
containerd in the middle of an experiment, so hold the packages and upgrade
them by hand:

```bash
sudo apt-mark hold docker-ce docker-ce-cli containerd.io  # Docker packages
sudo apt-mark hold docker.io containerd                   # Ubuntu packages
```

## Host settings

These settings matter on a host that runs many Firecracker VMs. minimega logs a
`firecracker host tuning` warning at startup for each of the first three that
is not set this way, and does not check the other two.

- Mount cgroup v2 with `favordynmods`, or each cgroup change of the jailer gets
  slow with many VMs. Run this again after each boot:
  `sudo mount -o remount,favordynmods /sys/fs/cgroup`
- Set transparent hugepages to `madvise`, because `always` makes each small VM
  use more host memory:
  `echo madvise | sudo tee /sys/kernel/mm/transparent_hugepage/enabled`
- Turn off KSM, which costs host CPU and does nothing for Firecracker VMs:
  `echo 0 | sudo tee /sys/kernel/mm/ksm/run`
- Stop systemd-udevd from setting a MAC address on each new minimega tap.
  Write this to `/etc/systemd/network/10-minimega.link`, then run
  `sudo udevadm control --reload`:

  ```ini
  [Match]
  OriginalName=mega_tap*

  [Link]
  MACAddressPolicy=none
  ```

- If Open vSwitch runs on the host, set `OOMScoreAdjust=-1000` in a systemd
  drop-in file for `ovs-vswitchd.service` and `ovsdb-server.service`.

## Extras

### Host wrapper script and tab completion

The `docker/minimega-wrapper.sh` script lets you run `minimega` commands from
the host as if the binary were installed locally, by transparently forwarding
them to `docker exec` inside the running `minimega` container. It also takes
care of only allocating a pseudo-TTY (`-it`) when stdout is actually a
terminal, so its output can be safely piped or redirected (e.g. for bash tab
completion, see below) without picking up spurious `\r` characters.

Install it as `/usr/local/bin/minimega` so it's available on your `$PATH`:

```bash
sudo install -m 0755 docker/minimega-wrapper.sh /usr/local/bin/minimega
```

With that in place, you can run minimega commands directly:

```bash
minimega -e vm info
minimega -attach
```

#### Installing tab completion

minimega can generate its own tab-completion script for `bash`, `zsh`, or
`fish` via the `-completion` flag. Since the wrapper script forwards
`-completion` through to the minimega binary inside the container, you can
use it the same way you would the native binary.

To enable it for the current shell session:

```bash
source <(minimega -completion bash)  # bash
source <(minimega -completion zsh)   # zsh
minimega -completion fish | source   # fish
```

To enable it for every session, write the generated script somewhere your
shell's completion system will find it, e.g.:

```bash
# bash
minimega -completion bash | sudo tee /usr/share/bash-completion/completions/minimega >/dev/null

# zsh (write to a directory in your fpath)
minimega -completion zsh | sudo tee /usr/share/zsh/site-functions/_minimega >/dev/null

# fish
minimega -completion fish | sudo tee /usr/share/fish/vendor_completions.d/minimega.fish >/dev/null
```

With completion installed, typing `minimega -e vm sta<TAB>` will complete to
`minimega -e vm start`, the same way tab completion works at the minimega
command prompt itself.

> [!TIP]
> The `minimega` Docker image ships with the `bash-completion` package and a
> pre-generated completion script at
> `/usr/share/bash-completion/completions/minimega`, so bash tab completion
> works out of the box for interactive shells inside the container, e.g.
> `docker exec -it minimega bash`.

### Convenience aliases

```bash
cat <<EOF >> ~/.bash_aliases
alias mm='docker exec -it minimega minimega -e'
alias mminfo='mm .columns name,state,ip,snapshot,cc_active vm info'
alias mmsum='mm .columns name,state,cc_active,uuid vm info summary'
alias minimega='docker exec -it minimega minimega'
alias ovs-vsctl='docker exec -it minimega ovs-vsctl'
EOF

source ~/.bash_aliases
```

> [!TIP]
> On Ubuntu, `~/.bash_aliases` should be auto-sourced by `~/.profile` or
> `~/.bashrc` on login, so the source command is only needed to load them into
> the current session.

### minimega and miniweb configuration

The order of precedence for configuration options is:
1. Existing environment variables
2. Variables in `/etc/default/minimega`
3. A set of defaults in the `start-minimega.sh` script

The defaults set for minimega are:

```shell
MM_BASE=/tmp/minimega
MM_FILEPATH=/tmp/minimega/files
MM_BROADCAST=255.255.255.255
MM_VLANRANGE=101-4096
MM_PORT=9000
MM_DEGREE=1
MM_CONTEXT=minimega
MM_LOGLEVEL=info
MM_LOGFILE=/var/log/minimega.log
MM_FORCE=true
MM_RECOVER=false
MM_CGROUP=/sys/fs/cgroup
MM_ABSSNAPSHOT=false
MM_FIRECRACKER_DIR=/var/lib/minimega/firecracker
MM_FIRECRACKER_UID_BASE=2000000000
MM_FIRECRACKER_LAUNCH_PARALLEL=0
MM_FIRECRACKER_START_PARALLEL=0
MM_OOM_SCORE_ADJ=
```

See [OOM killer](#oom-killer) for `MM_OOM_SCORE_ADJ`.

The defaults set for miniweb are:

```shell
MINIWEB_ROOT=/opt/minimega/web
MINIWEB_HOST=0.0.0.0
MINIWEB_PORT=9001
MINIWEB_APPEND=
MINIWEB_ENABLED=true
```

Set `MINIWEB_ENABLED=false` to run without miniweb. Any value other than `true`
or `false` is an error, and the script exits before it starts anything.

The default miniweb root contains the bundled documentation under `docs/`.
When `MINIWEB_ROOT` points elsewhere, the documentation remains available
inside the container at `/opt/minimega/docs` but is not served automatically.

These values can be overwritten either by passing environment variables to
Docker when starting the container or by binding a file to
`/etc/default/minimega` in the container that contains updated values.

> [!NOTE]
> If a value is specified both as an environment variable to Docker and in
> the file bound to `/etc/default/minimega`, the existing non-empty environment
> variable will be used.

> [!WARNING]
> If the port is changed for minimega or miniweb and standard container
> networking is used (not host networking), then the `ports` section in your
> `docker-compose.yml` or `-p` arguments to `docker run` will need to be updated
> to the new value(s) specified.

Additional values can be appended to the minimega command by using the
`MM_APPEND` environment variable, for example:

```shell
MM_APPEND="-hashfiles -headnode=foo1"
```

In the same way, the `MINIWEB_APPEND` environment variable appends values to
the miniweb command, but images of release 3.4.0 and earlier ignore it. For
example, to require a password and use TLS, with the three files mounted into
the container:

```shell
MINIWEB_APPEND="-passwords=/etc/miniweb/passwords -cert=/etc/miniweb/cert.pem -key=/etc/miniweb/key.pem"
```

Docker keeps quote characters in a `docker run --env-file` file and in the list
form of a Compose `environment` key, so write the value without quotes there.
If a word of the value is neither a flag nor the value of a flag, miniweb
exits with an error.

By default, miniweb asks for no password and listens on all addresses. With
the Compose file, set `MINIWEB_HOST=127.0.0.1` to limit miniweb to the host.

A miniweb password does not protect the other ports. With the Compose file,
the mesh port (9000) and the VNC and console ports of the VMs accept
connections on every address of the host, with no authentication. Limit them
with a host firewall or a trusted network. See
[Security considerations](../doc/content/articles/security.md).

### Linux containers

minimega can launch `container` type VMs in the Docker container, on a host
with cgroup v1 or cgroup v2. On a cgroup v2 host, `start-minimega.sh` moves the
processes of the Docker container to a child cgroup (`init`) and enables the
`cpu` and `memory` controllers, because cgroup v2 only gives controllers to the
children of a cgroup that holds no processes. It then sets `MM_CGROUP` to the
cgroup of the Docker container, also with `--cgroupns host`, so the cgroups of
the containers are below it and stop with the Docker container. This needs the
writable cgroup filesystem that `--privileged` provides, and the `cpu` and
`memory` controllers in `cgroup.controllers` of the cgroup of the Docker
container. Without them, `start-minimega.sh` logs an error and minimega does
not launch containers. To add them, enable them in the `cgroup.subtree_control`
file of each cgroup above the cgroup of the Docker container.

### Open vSwitch configuration

The docker container `start-minimega.sh` script takes care of starting
Open vSwitch server using the
[`ovs-ctl`](https://docs.openvswitch.org/en/latest/ref/ovs-ctl.8/) program.

Additional values can be appended to the `ovs-ctl start` command by using the
`OVS_APPEND` environment variable, for example if you are running the
ovsdb-server externally and only need the Open vSwitch client:

```shell
OVS_APPEND="--no-ovsdb-server --no-ovs-vswitchd"
```

The client then needs the database socket of the external server. Mount the
Open vSwitch run directory of the host, usually `/var/run/openvswitch`, at the
same path in the container. Also run the container with `--network host` in
place of the `-p` options, because the Open vSwitch of the host can attach
only the taps that are in the host network.

The script has the ability to optionally add host Ethernet interface(s) to a
Open vSwitch bridge using the `OVS_HOST_IFACE` environment variable. The format
of the variable is `<bridge>:<port>[,<port>,...]`.

> [!CAUTION]
> The OVS bridge to add the interface(s) to __*must be specified*__

For example, the following will add the `eth0` host interface to the `phenix`
OVS bridge, creating the bridge if it doesn't exist already:

```shell
OVS_HOST_IFACE: phenix:eth0
```

Multiple interfaces can also be specified:

```shell
OVS_HOST_IFACE=phenix:eth0,eth1,eth2
```
