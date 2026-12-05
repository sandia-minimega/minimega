# Mesh Heal

## Introduction

A minimega node can stop while the rest of the mesh keeps running.
Mesh heal brings such a node back.
You run it on the head node, the node where you run `deploy launch`.
Mesh heal first tries to dial the missing node.
If that does not work, it starts minimega on the node again over ssh.

Mesh heal is off by default.
Nothing happens until you run `mesh heal on`.

## Requirements

Mesh heal logs in to each peer with ssh.
It cannot type a password.
Check these items before you turn it on.

* The head user must log in to each peer with an ssh key and no prompt.
* If you use the `sudo` option, the ssh user must have `NOPASSWD` sudo on each peer.
* The head node must be able to copy a file to each peer with scp.
* The peer host key must be known, or ssh must be able to add it.
  Mesh heal uses `StrictHostKeyChecking=accept-new`.
  It adds a new host key and rejects a changed key.

Mesh heal runs ssh with `BatchMode=yes` and `ConnectTimeout=10`.
Each ssh or scp command has a 60 second limit.
Mesh heal does not store passwords or keys.

## The expected list

Mesh heal cannot know which nodes are missing unless it has a list of nodes
that must be present.
This is the expected list.
Two sources fill it.

1. `deploy launch` adds each host that it starts.
   A host that failed to copy or start is not added.
   The source column shows `deploy`.
2. `mesh heal expect` adds hosts by hand. The source column shows `expect`.

Mesh heal does not learn hosts from `mesh list`.
A node that left on purpose must not look like a fault.

The list is in a JSON file.
The default path is `/etc/minimega/heal.json`.
Use the `-healfile` flag to change the path.
The file keeps these items for each host:

* the ssh name and the mesh name
* the flags of the latest launch
* the last VM count
* the namespaces of the host
* the pause flag
* the source
* `relaunch_opt_in`

If the file does not exist, the list is empty and mesh heal has no work.
If minimega cannot read the file, every heal command fails with an error.
Minimega never writes over a file that it cannot read.
Fix or remove the file, then run the command again.
`deploy launch` writes the file only when heal is on or the file exists.
Before that, minimega keeps the deployed hosts in memory only.
`mesh heal on` creates the file.
Minimega reads the file again when it starts.
Heal stays off after a restart until you run `mesh heal on`.

Mesh names come from the host name.
Ssh names can be a full domain name, an IP address or a range item.
Mesh heal removes the domain part to match them.
It records the mesh name when the host first joins the mesh.
A host that has no match has the state `unmapped`.
Mesh heal never starts minimega on an unmapped host.

## Commands

All heal commands run on the head node only.
Minimega rejects them when they arrive over meshage.

`mesh heal on [user] [sudo]`
: Start mesh heal.
  The `user` is the ssh user.
  The `sudo` option runs minimega with `sudo`.
  Before it starts, heal asks the mesh if another node runs heal.
  If one does, the command fails.
  Only one node should run heal.

`mesh heal off`
: Stop mesh heal.
  Heal ends the ssh command of an action that runs.
  A start that already ran is not undone.
  The status of each host shows `off`.
  The next `mesh heal on` starts with new timers.

`mesh heal status`
: Show one row for each host.
  The columns are host, state, missing-since, attempts, last-attempt,
  last-error and source.
  The data of the response has the same rows in JSON form.

`mesh heal expect <hosts>`
: Add hosts to the expected list.
  You can use a range, for example `kn[1-3]`.

`mesh heal expect clear`
: Remove all hosts from the list.

`mesh heal retry <host>`
: Let a host in the state `failed` or `failed-recovery` try again.
  The command clears the counters of the host.

`mesh heal pause <host>`
: Leave a host alone.
  Use this command before maintenance or before you power off a node.

`mesh heal resume <host>`
: Watch a paused host again.

Example:

    minimega$ deploy launch kn[1-3]
    minimega$ mesh heal on root sudo
    minimega$ mesh heal status
    host | state | missing-since | attempts | last-attempt | last-error | source
    kn1  | ok    |               | 0        |              |            | deploy
    kn2  | ok    |               | 0        |              |            | deploy
    kn3  | ok    |               | 0        |              |            | deploy

## States

| State | Meaning |
|-------|---------|
| `ok` | The host is in the mesh. |
| `missing` | The host left the mesh. Heal waits for the grace time or the backoff time. |
| `dialing` | Heal runs `mesh dial` for the host. |
| `relaunching` | Heal starts minimega on the host. |
| `failed` | Heal made all attempts, or it reached the hourly limit. Heal stops. Run `mesh heal retry`. |
| `failed-recovery` | The new minimega wrote "recovery failed" in its log. Heal stops. Fix the VM files on the host, then run `mesh heal retry`. |
| `unreachable-alive` | Minimega still runs on the host, but the host is not in the mesh. Heal does not start a second one. It only dials. |
| `unmapped` | Heal does not know the mesh name of the host. Heal does not act. |
| `paused` | You paused the host. Heal does not act. |
| `rejoined-empty` | The host came back, but it has fewer live VMs than before. A live VM is building, running or paused. Heal shows a warning. The state changes to `ok` when the VM count is as before. |
| `off` | Heal is off. |

## Timing

Heal checks the mesh every 10 seconds.
The mesh list changes about every 10 seconds, so heal sees a loss 10 to 20 seconds late.
Heal has these times and limits.

* Grace: heal waits 30 seconds after it first sees a host missing.
* Quiet time: heal does not act within 30 seconds after it last saw the host.
* Dial: heal runs `mesh dial` first and waits 15 seconds.
* Relaunch: if the dial does not work, heal starts minimega on the host.
  Then heal dials the host up to 3 times from the head.
  The head usually has no peers of its own,
  so the new node would not join without this dial.
  Heal waits 60 seconds for the host to appear.
* Backoff: the wait between attempts is 30, 60, 120, 240 and 480 seconds.
* Attempts: heal makes at most 5 attempts. After that the state is `failed`.
* Hourly limit: heal starts minimega at most 10 times for each host in one hour.
* Reset: the counters reset after the host stays in the mesh for 10 minutes.
  If a host falls again within 10 minutes after a relaunch, the relaunch counts as a failed attempt.
  The wait grows, and after 5 attempts the state is `failed`.
* Parallel work: heal works on at most 2 hosts at the same time.
  It runs one action at a time for each host.
* Action limit: an action that does not answer in 5 minutes counts as failed.
* The commands `mesh heal pause`, `mesh heal expect clear` and `mesh heal off`
  end the ssh command of a relaunch that runs.
  A minimega that the relaunch already started keeps running.
* Heal dials the mesh name of a host first. If that fails, it dials the ssh name.

Partition guard: when more than half of the hosts are missing, heal suspects
a network problem on the head side and does not relaunch.
This counts as a failed attempt.
The wait grows, and after 5 attempts the state is `failed`.
The status shows "partition suspected" as the last error.
If many hosts really stopped, run `mesh heal retry` for each failed host.
After a retry, the guard does not hold that host back until heal sees it again.

A TCP link to a host that has lost its network can stay up for minutes.
The host then stays in the mesh list, and heal sees no fault.

## Safe relaunch

Heal must not start a second minimega on a live host.
A second start with `-recover=true` would delete the control socket file of the live one.
Before each relaunch, heal does these checks over ssh.

1. The head must have a non-loopback network address.
   If not, heal suspects the head and does not relaunch.
2. If ssh fails, heal does not relaunch. The attempt counts as failed.
3. Heal reads `<base>/minimega.pid` and checks the process.
   Heal also looks for a process named `minimega` or `minimega_deploy`.
   If one runs, heal does not relaunch.
   If the pid file is not readable, for example when minimega runs as root, only
   this process check works. If `pgrep` is missing on the peer, heal does not relaunch.
   Heal runs all remote checks under `sh`.
   The state is `unreachable-alive`, and heal only dials.
4. If a service unit named `minimega` or `docker-minimega` is active,
   heal does not relaunch.
   You can allow it for one host.
   Set `"relaunch_opt_in": true` for that host in the heal file.
5. Heal reuses the newest `minimega_deploy_*` file in `/tmp` on the peer.
   If there is none, heal copies the head binary with scp.
   Heal copies to a temporary name and renames the file after the copy ends,
   so a copy that stopped half way is never reused.
   After a start that did not fail, heal deletes the older copies.

Heal starts minimega with the flags of the latest launch.
If none are stored, heal uses the flags of the head.
Heal adds `-recover=true` and `-force=false` at the end.
Heal warns when the `-base` path of the host differs from the head.
Heal writes the output of the new minimega to `/tmp/heal_<host>.log`
and `/tmp/heal_<host>.log.err` on the peer.
The ssh user opens these files before the start, so they work with `sudo`.
If the ssh user cannot open them, the start fails.
Five seconds after the start, heal reads these files for up to 15 seconds.
If they contain "recovery failed", the state is `failed-recovery`.

## Limits

* VM recovery works only for live QEMU processes.
  Minimega with `-recover` finds QEMU processes that still run.
  A VM whose process is gone has the state `QUIT`.
  Containers and launches that did not finish are not recovered.
* One bad VM directory makes recovery fail, and minimega exits.
  Heal stops at `failed-recovery` and does not retry.
* A systemd unit with `KillMode=control-group` kills QEMU together with minimega.
  A Docker stop does the same.
  After a crash, the VMs are gone.
  Use `KillMode=process` if you want the VMs to survive.
* A node that reboots loses its temp directory and its QEMU processes.
  Heal starts an empty node.
  The state is `rejoined-empty`.
* Android VMs are not recovered. They are lost.
* Heal does not heal the head node.
  If the head stops, heal stops.
  Run the head under a supervisor, and use `-recover` on it.
  After the head restarts, run `mesh heal on` again.
* Heal puts a rejoined host back into its namespaces.
  If it cannot, it writes a warning.
* Two heal nodes would double the relaunch rate.
  The check in `mesh heal on` reduces the risk, but it is not a lock.
* Heal does not know why you removed a host.
  Use `mesh heal pause <host>` before you hang up, reboot or redeploy a node.
  Use `mesh heal expect clear` to forget all hosts.
* `deploy launch` itself still uses `StrictHostKeyChecking=no`.
  Only heal uses `accept-new`.

## Log messages

Heal writes these lines to the minimega log.

    heal: host kn2 missing 30s
    heal: dial kn2 ok
    heal: relaunch kn2 attempt 1/5
    heal: kn2 back after 95s
    heal: kn2 failed
