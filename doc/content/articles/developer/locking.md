---
description: The locks in the minimega source code, the conventions for their use, and the order in which threads acquire them to prevent deadlocks.
---

# Locking


## Introduction

minimega is highly concurrent and uses many locks in order to avoid data races.
This leads to many potential deadlocks which this article aims to prevent.

### Locking conventions

In general, locks should only be used in the file where they are defined. Files
typically include a type definition and some number of functions that operate
on those types. Therefore, if a file defines a lock, most of the functions that
are semantically related to the lock should be defined in the same file.

We are in the process of moving towards a naming convention within minimega --
if both an `exported` and `internal` function exist, the exported function
acquires any necessary locks and then invokes the internal function. For
example:

```golang
// FindVM finds a VM in the active namespace based on its ID, name, or UUID.
func (vms VMs) FindVM(s string) VM {
    vmLock.Lock()
    defer vmLock.Unlock()

    return vms.findVM(s)
}

// findVM assumes vmLock is held.
func (vms VMs) findVM(s string) VM {
```

Developers should read the function description to determine if the call site
already holds the requisite locks. If the requisite locks are held, the
developer should annotate the call sites with `// LOCK: ...` to make it clear
that calling the internal function is indeed correct.

### Locks in minimega

#### `cmdChannel`

`cmdChannel` is a channel that acts as a lock to serialize all commands from the
CLI, meshage, domain socket, and other sources. All `cli*` handlers assume this
channel is used for synchronization when they are invoked. `runCommands`, which
wraps `minicli.ProcessCommand`, adds commands to the `cmdChannel` and should be
used for all asynchronous tasks (e.g. handling meshage requests).
`minicli.ProcessCommand` should only be called by `runCommands`.

This channel greatly reduces the overall locking in minimega.

#### `vmLock`

`vmLock` synchronizes all access to the global `VMs` map. All exported functions
on the `VMs` type handle locking automatically. Developers should not range over
the `VMs` map or access a VM by key -- these functionalities should only be
performed by the exported functions.

#### `VM.lock`

`VM.lock` synchronizes all access to a single VM including performing lifecycle
operations, updating attributes, and accessing tags.

!!! note
    Newly created VMs are returned in the `locked` state. This ensures that
    the only valid operation on a new VM is `Launch`.

A VM in the `QUIT` or `ERROR` state has no process. Only call `setErrorf` once
the process has exited, or hold `VM.lock` until it does. For other errors, use
`setRecoverableErrorf`, which leaves the state unchanged.

QMP commands hold `VM.lock`, and often `vmLock`, until QEMU answers. Send them
only through `request` or `Raw` in the `qmp` package, which time out. Memory
dumps and HMP commands sent through `Raw` have no timeout.

`vm save` releases `VM.lock` while QEMU copies a disk and holds the VM's
`saveLock` throughout. Acquire `saveLock` before `VM.lock`. Methods that start
the guest or add or remove a device must not wait for `saveLock`: they call
`checkSaving` under `VM.lock` and return its error. After code releases and
re-acquires `VM.lock`, the VM may have a new QEMU: compare `vm.kill` with its
earlier value before using `vm.q`.

#### `meshageCommandLock`

`meshageCommandLock` ensures that only one `meshageSend` operation can occur at
a time. The lock is released once all the responses are read from the returned
channel.

#### `containerInitLock`

`containerInitLock` ensures that we only initialize the container environment
for minimega once, when we try to launch the first container.

#### `namespaceLock`

`namespaceLock` synchronizes all operations regarding namespaces including
getting and setting the active namespace and creating a new namespace. The
exported `*Namespace` functions acquire this lock automatically. We currently
do not use this lock to synchronize access to the underlying Namespace structs
-- these should be synchronized via the `cmdChannel` used by `runCommands`.

#### `vlanUseLock`

`vlanUseLock` (not a mutex) lets `clear vlans blacklist` wait for commands that
looked up a VLAN before it was held. A command that stores a looked-up VLAN in
a VM, VM configuration, or host tap calls `vlanUseLock.Use` before the lookup
(and before `vmLock`) and ends the use once it is stored. `vlanUseLock.Wait`
waits only for earlier uses and blocks no other command. Do not hold a lock or
a use while calling `Wait`.

#### `Namespace.configLock`

`Namespace.configLock` protects the VM configuration, the saved VM
configurations, the VM queue, the launching VMs, the scheduler assignment, the
bridges, and the settings for queueing and load of a namespace. Hold it to
read these fields from a different goroutine. `clear vlans blacklist` holds it
to read the VM configurations and the queues of all namespaces. It is one of the
other locks: acquire it after `VM.lock`. Do not acquire other minimega locks,
apart from `hostsMu`, or send commands while you hold it. `ns add-hosts` and
`ns del-hosts` are the exception: they hold it while they acquire the locks of
the namespace captures and send commands to the hosts.

#### Other `Namespace` locks

Do not acquire other minimega locks while holding one of these.

- `hostsMu` protects the hosts. Read them with `hostSet` and replace them with
  `setHosts`. A map of hosts does not change after `setHosts` stores it. You can
  acquire this lock while you hold `configLock`.
- `statsMu` protects the status of the scheduler. The removal of a namespace
  acquires it while it holds `namespaceLock`.
- `affinityMu` protects the settings and the CPU sets of `optimize affinity`.
- `captures.mu` protects the list of the captures and the settings for new
  captures. Do not hold it while you stop a capture or make its row, because
  both acquire the locks of the bridge.
- `tapMu` protects the names of the host taps and of the mirrors. Use them only
  with `addName`, `delName`, `hasName`, and `listNames`.
- `ccMu` protects the `cc` filter, the `cc` prefix, the list of `cc` mounts, the
  `cc mount` commands that still run, and the VMs that a command mounts or
  unmounts. Do not hold it during a mount, an unmount, or a message to a client.

Do not acquire other minimega locks while you hold one of them.

`scheduleMu` is not a small lock. `Schedule` holds it from the copy of the VM
queue until the VMs leave the queue, so that two launches do not launch the same
VMs. A dry run holds it until it stores the assignment. When the queue or the
hosts change before that, the dry run makes a new assignment. A `vm launch` that
fails holds it while it removes its VMs from the queue. The launch of the VMs
runs without it. While `Schedule` holds it, `host` and `vm info` run on the
hosts of the namespace. These commands acquire other locks, such as
`namespaceLock` and `vmLock`. Do not hold a lock when you call `Schedule`, and
do not call `Schedule` from a command that it runs.

`launchEnded` is a condition variable of `configLock`, not a lock of its own. A
different launch can take the VMs of a `vm launch` command from the queue. The
command then calls `waitLaunch`, which waits on `launchEnded` until that launch
ends. Do not hold a lock when you call `waitLaunch`, and do not call it from a
launch.

#### `netflowLock`

`netflowLock` protects the netflow timeout and serializes the captures that
create or destroy netflow objects. Acquire it before the locks of the `bridge`
and `gonetflow` packages. Never acquire `namespaceLock` while holding it:
removing a namespace acquires them in the other order. Do not hold it while a
netflow writer opens or closes its output, which can take minutes.

Destroying a bridge destroys its netflow object without `netflowLock`. A writer
that opens its output during that time does not start.

#### `stateMu`

`stateMu` serializes writes of the `vlans`, `taps`, and `bridges` state files.
Under it, acquire only the bridge and VLAN locks that the file contents need.
`writeState` may be called with `namespaceLock` or `VM.lock` held, but not
`tapMu`.

#### `meshageVMWaitersLock`

`meshageVMWaitersLock` protects the list of launches waiting for a peer. Do not
acquire another lock or send a message while holding it.

#### `deployLock`

`deployLock` protects the flags, stdout, and stderr of `deploy`. Do not acquire
another lock or send a message while holding it.

#### `logStateLock`

`logStateLock` protects the log level, log file, log ring, and mesh logger node,
along with their loggers in `minilog`. While holding it, acquire only locks in
other packages, and do not open a log file or connect to a syslog server. A
`minilog` writer must never acquire `logStateLock`: `minilog` calls writers
with the logger lock held.

### Hierarchy of locks

One way to prevent deadlocks in programs with multiple locks is to ensure that
threads always acquire locks in the same order. We attempt to follow this idea
and have defined the following hierarchy:

```mermaid
flowchart TD
    A[cmdChannel] --> V[vlanUseLock]
    V --> B[vmLock]
    B --> C[VM.lock]
    C --> D[All other locks]

    subgraph M[minimega package]
        A
        V
        B
        C
        D
    end

    M ==> O[Locks in other packages]
```

Developers must ensure that any blocking operations on channels do not
implicitly pass locks to threads in violation with the hierarchy.

There are two exceptions: `saveLock` is acquired before `VM.lock`, and
`Schedule` holds `scheduleMu` while the commands that it runs acquire `vmLock`.

### Locking in other packages

Other packages may contain their own locking mechanisms. We need to be careful
about other packages using callbacks from minimega (or sending via goroutine)
to ensure that we do not create a deadlock. Below we detail the packages where
this may occur.

#### ipmac

We (incorrectly) allow a data race (but avoid a deadlock!).

!!! note
    This **should** be fixed... (see #549).

#### ron

We register VMs with ron so that it can query a VM's tags, namespace, and set
that CC is active. These operations all acquire the VM lock. In order to avoid
a potential deadlock, VMs should not call any ron operations while holding
their own lock (with the exception of `ron.Server.RegisterVM` -- the VM is not
registered so it cannot cause a deadlock).
