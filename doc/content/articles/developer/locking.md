---
description: The locks in the minimega source code, the conventions for their use, and the order in which threads acquire them to prevent deadlocks.
---

# Locking


<a id="TOC_1."></a>

## Introduction

minimega is highly concurrent and uses many locks in order to avoid data races.
This leads to many potential deadlocks which this article aims to prevent.

<a id="TOC_1.1."></a>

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

<a id="TOC_1.2."></a>

### Locks in minimega

<a id="TOC_1.2.1."></a>

#### `cmdChannel`

`cmdChannel` is a channel that acts as a lock to serialize all commands from the
CLI, meshage, domain socket, and other sources. All `cli*` handlers assume this
channel is used for synchronization when they are invoked. `runCommands`, which
wraps `minicli.ProcessCommand`, adds commands to the `cmdChannel` and should be
used for all asynchronous tasks (e.g. handling meshage requests).
`minicli.ProcessCommand` should only be called by `runCommands`.

This channel greatly reduces the overall locking in minimega.

<a id="TOC_1.2.2."></a>

#### `vmLock`

`vmLock` synchronizes all access to the global `VMs` map. All exported functions
on the `VMs` type handle locking automatically. Developers should not range over
the `VMs` map or access a VM by key -- these functionalities should only be
performed by the exported functions.

<a id="TOC_1.2.3."></a>

#### `VM.lock`

`VM.lock` synchronizes all access to a single VM including performing lifecycle
operations, updating attributes, and accessing tags.

Note: newly created VMs are returned in the `locked` state. This ensures that
the only valid operation on a new VM is `Launch`.

A VM in the `QUIT` or `ERROR` state has no process. Call `setErrorf` only when
the process has ended, or hold `VM.lock` until it ends. For other errors, call
`setRecoverableErrorf`, which keeps the state.

A command to QEMU holds `VM.lock`, and often `vmLock`, until QEMU answers. Send
it only through `request` or `Raw` of the `qmp` package, which limit the wait
for the answer. The write of the command and the connection of a launch have no
limit.

`vm save` frees `VM.lock` while QEMU copies a disk, and it holds `saveLock` of the
VM, so that only one `vm save` of a VM runs at a time. Acquire `saveLock` before
`VM.lock`. When code frees `VM.lock` and takes it again, the VM can have a new QEMU:
compare `vm.kill` with its earlier value before you use `vm.q`.

During the save, `VM.saving` is set. It needs `VM.lock`. A method that starts the
guest or changes its devices calls `checkSaving` after it takes `VM.lock`, and
returns the error at once. It must not wait for `saveLock`.

<a id="TOC_1.2.4."></a>

#### `meshageCommandLock`

`meshageCommandLock` ensures that only one `meshageSend` operation can occur at
a time. The lock is released once all the responses are read from the returned
channel.

<a id="TOC_1.2.5."></a>

#### `containerInitLock`

`containerInitLock` ensures that we only initialize the container environment
for minimega once, when we try to launch the first container.

<a id="TOC_1.2.6."></a>

#### `namespaceLock`

`namespaceLock` synchronizes all operations regarding namespaces including
getting and setting the active namespace and creating a new namespace. The
exported `*Namespace` functions acquire this lock automatically. We currently
do not use this lock to synchronize access to the underlying Namespace structs
-- these should be synchronized via the `cmdChannel` used by `runCommands`.

<a id="TOC_1.2.7."></a>

#### `vlanUseLock`

`vlanUseLock` lets `clear vlans blacklist` wait for commands that looked up a
VLAN before the VLAN was held. It is not a mutex. A command that looks up a
VLAN and then stores it in a VM, a VM configuration, or a host tap calls
`vlanUseLock.Use` before the lookup. The command ends the use after it stores
the VLAN. `clear vlans blacklist` calls `vlanUseLock.Wait`, which waits only for
the uses that started before it. Other commands do not wait for `Wait`. Call
`Use` before `vmLock`. Do not hold a lock or a use while you call `Wait`.

<a id="TOC_1.2.8."></a>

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

<a id="TOC_1.2.9."></a>

#### Small locks of a `Namespace`

These locks protect one part of a namespace each:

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

<a id="TOC_1.2.10."></a>

#### `netflowLock`

`netflowLock` protects the netflow timeout, and the creation and the removal of
netflow objects by the captures. It also protects the count of the captures that
start on each object, so that the stop of one capture does not remove the object
of a capture that starts. Acquire it before the locks of the `bridge` and
`gonetflow` packages. The removal of a namespace acquires it while it holds
`namespaceLock`, so do not acquire `namespaceLock` while you hold it. Do not hold
it while a netflow writer opens or closes its output: a connection to a remote
host can take minutes.

The destroy of a bridge also removes the netflow object of the bridge. It does
not acquire `netflowLock`, and holds only the lock of the `bridge` package. A
writer that opens its output during that time does not start.

<a id="TOC_1.2.11."></a>

#### `stateMu`

`stateMu` lets one write of the state files `vlans`, `taps`, and `bridges` run at
a time. `writeState` holds it while it makes the text and writes the file. While
you hold it, take only the lock of the bridges or the lock of the VLANs, which
the texts need. You can hold `namespaceLock` or `VM.lock` when you call
`writeState`. Do not hold `tapMu`.

<a id="TOC_1.2.12."></a>

#### `meshageVMWaitersLock`

`meshageVMWaitersLock` protects the list of the launches that wait for a peer.
Do not acquire another lock, and do not send a message, while you hold it.

<a id="TOC_1.2.13."></a>

#### `deployLock`

`deployLock` protects the flags, stdout, and stderr of `deploy`. Do not acquire
another lock, and do not send a message, while you hold it.

<a id="TOC_1.2.14."></a>

#### `logStateLock`

`logStateLock` protects the log level, the log file, the log ring, and the node
of the mesh logger, and their loggers in `minilog`. The `log` and `clear log`
commands acquire it. While you hold it, acquire only the locks of other
packages, such as the lock of the mesh node or the lock of the loggers. Do not
hold it while you open a log file or connect to a syslog server, because both
can block. `minilog` calls the writer of a logger while it holds the lock of the
loggers, so a writer must not acquire `logStateLock`.

<a id="TOC_1.3."></a>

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

<a id="TOC_1.4."></a>

### Locking in other packages

Other packages may contain their own locking mechanisms. We need to be careful
about other packages using callbacks from minimega (or sending via goroutine)
to ensure that we do not create a deadlock. Below we detail the packages where
this may occur.

<a id="TOC_1.4.1."></a>

#### ipmac

We (incorrectly) allow a data race (but avoid a deadlock!).

Note: this **should** be fixed... (see #549).

<a id="TOC_1.4.2."></a>

#### ron

We register VMs with ron so that it can query a VM's tags, namespace, and set
that CC is active. These operations all acquire the VM lock. In order to avoid
a potential deadlock, VMs should not call any ron operations while holding
their own lock (with the exception of `ron.Server.RegisterVM` -- the VM is not
registered so it cannot cause a deadlock).
