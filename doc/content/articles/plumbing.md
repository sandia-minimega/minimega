---
description: Connect VMs, processes, and minimega instances with named pipes and pipelines that work across a cluster.
---

# Plumbing (pipes)

Plumbing moves line-oriented data between VMs, processes on guests or hosts,
and minimega instances. It is a distributed version of UNIX pipes: any number
of readers and writers can attach to a named pipe from anywhere in the cluster,
and pipelines connect pipes through external programs.

When the output of one program must drive another program, use plumbing. The
two programs can both be in VMs, both be on the host, or one of each.

Any guest that takes part needs miniccc. See [Command and Control (cc)](cc.md) for
the guest side.

## Pipes

A pipe is a named I/O point. Unlike a UNIX pipe, it carries newline-delimited
messages and not a byte stream. This is why it can have any number of readers
and writers at once.

A pipe delivers a write to the readers that the mode of the pipe selects. If
there are no readers, the pipe discards the message, and it keeps no messages
for a reader that attaches later. A write can return before the readers consume
the message. The `pipe` command queues its messages, and the pipe delivers them
in order, so a slow reader delays the messages behind it. A slow reader on the
same host can also slow a writer that streams lines, such as `minimega -pipe`. A
reader on a different host does not slow the writer, and its messages wait in
memory on that host.

Each message is at most 1 MiB. If a single input line exceeds that size,
`minimega -pipe` and `miniccc -pipe` exit with an error.

Pipes belong to the namespace that they are created in, so you can reuse the
same name between experiments. To reach a pipe in another namespace, use
`<namespace>//<pipe>`, which is also the name that `pipe` displays.

You can attach to a pipe from four places:

- The minimega CLI, with `pipe <name> <data>` to write.
- The host shell, with `minimega -pipe <name>`, which connects standard input
  and output to the pipe until standard input closes. A bare name means a pipe
  in the default `minimega` namespace. For any other namespace, use
  `<namespace>//<name>`.
- A guest shell, with `miniccc -pipe <name>`, which does the same through the
  cc connection.
- A program started with `cc exec` or `cc background`, by prefixing the
  command with `stdin=`, `stdout=` or `stderr=` pairs.

Start a reader on the host:

```bash
minimega -pipe foo
```

Write from another shell and from the minimega prompt:

```bash
echo "Hallo von minimega!" | minimega -pipe foo
```

```minimega
pipe foo "Or would you rather use English?"
```

The reader prints both lines. The same commands work from a VM with
`miniccc -pipe foo` and from any other minimega instance in the mesh.

A `minimega -pipe` process prints the lines that others write to the pipe, and
not the lines that it writes itself. A `miniccc -pipe` process also gets its own
lines back. When the standard input of `minimega -pipe` closes, it exits after
minimega writes all of its lines to the pipe, so a slow reader can delay the
exit.

Attach the streams of a guest program directly:

```minimega
cc exec stdin=foo my_program
cc background stdin=foo stdout=bar my_program
```

### The pipe API

A pipe comes into existence on its first read, write, mode change or via.
`pipe` with no arguments lists the pipes in the current namespace:

```text
minimega$ pipe
host | name          | mode        | readers | writers | count | via | previous
mm1  | minimega//bar | all         | 1       | 1       | 3     |     | a message!
mm1  | minimega//foo | round-robin | 2       | 2       | 12    |     | hello
```

`count` is the number of messages that the pipe carried, and `previous` is the
last message. `clear pipe <name>` deletes a pipe and closes its readers, which
receive an end of file. `clear pipe` alone deletes every pipe. A delete fails
while the pipe has open writers, such as a running `minimega -pipe` or
`miniccc -pipe` session, so close the writers first.

### Delivery modes

By default, a message goes to every reader (`all`). The other two modes deliver
each message to exactly one reader, including readers on other hosts, which
turns a pipe into a work queue:

```minimega
pipe foo mode round-robin
pipe foo mode random
clear pipe foo mode
```

`clear pipe <name> mode` returns the pipe to `all`.

A `minimega -pipe` process that writes to the pipe is never the reader that gets
its own message. A `miniccc -pipe` process can be that reader.

### Logging a pipe

To see what flows through a pipe without attaching a reader, turn on logging.
minimega then writes every message to its log at the `debug` level as
`pipe <name>: <message>`:

```minimega
log level debug
pipe foo log true
clear pipe foo log
```

### Vias

A via is an external program that runs once for every reader on every write. It
gets the message on its standard input, and minimega delivers its output to
that reader in place of the original message. In the round-robin and random
modes, the via runs only for the reader that gets the message. Use vias for
values that differ per reader. In this example, each reader on `foo` gets its
own normally distributed sample around the mean that the writer sent.

![A writer sends 1.5 to the pipe foo, and the via program normal gives each of three readers a different value](via.png){ data-title="A writer sends 1.5 to the pipe foo, and the via program normal gives each of three readers a different value" }

```minimega
pipe foo via normal -stddev 5.0
```

Here `normal` is a program that reads a mean from standard input and prints one
sample. When you write `1.5` to `foo`, every reader now gets a different value:

```bash
$ echo "1.5" | minimega -pipe foo

# on node A
$ minimega -pipe foo
2.35

# on node B
$ minimega -pipe foo
3.44
```

`clear pipe <name> via` removes the via. The program runs on the host where you
issue `pipe <name> via` and must be on the `PATH` of that host. minimega
forwards writes made on other hosts to that host first.

## Pipelines

`plumb` builds a pipeline from pipes and external programs, in the same order
that you write a shell pipeline. It treats each argument that is not an
executable on the host's `PATH` as a pipe. The programs run on the host where
you issue `plumb`. The pipes at either end are distributed as usual, so readers
anywhere in the experiment see the result.

```text
minimega$ plumb foo "sed -u s/foo/moo/" bar
minimega$ plumb
host | pipeline
mm1  | minimega//foo sed -u s/foo/moo/ minimega//bar

minimega$ pipe foo "the cow says foo"
minimega$ pipe
host | name          | mode | readers | writers | count | via | previous
mm1  | minimega//bar | all  | 0       | 1       | 1     |     | the cow says moo
mm1  | minimega//foo | all  | 1       | 0       | 1     |     | the cow says foo
```

Use `-u` (unbuffered) with `sed`, and the equivalent for other filters.
Otherwise, the program holds output until its buffer fills.

Because pipes accept multiple readers and writers, several linear pipelines
compose into trees and fan-in:

```minimega
plumb a b
plumb a c
```

A pipeline runs until its last stage ends. When a stage ends, minimega stops
the stages before it, and the stages after it get end of file and finish their
work. A pipe in the middle with a via on another node is the exception: the
later stages lose the values that the via has not returned yet.

To stop a pipeline, clear the first pipe, which sends end of file down the
chain, or remove the pipeline directly, which stops every stage at once:

```minimega
clear pipe foo
clear plumb minimega//foo sed -u s/foo/moo/ minimega//bar
clear plumb
```

`clear plumb` with a pipeline removes that pipeline, which you write as `plumb`
lists it or as you gave it to `plumb`. With no arguments, `clear plumb` removes
all pipelines.

!!! warning "Unguarded loops"
    A pipeline whose output reaches its own input forwards the same message
    forever and keeps a CPU busy on every host involved. Examples are
    `plumb foo cat foo` and two pipelines that form a cycle. Feed a loop
    through a stage that stops on its own (`head -n 100`, `grep -m 1`), or
    write to a different pipe.

### Writing a pipeline to a file

A `file://` argument writes every message that it receives to a file on the
host where you issue `plumb`. It must be the last element of the pipeline,
after at least one pipe or program. If the file exists, minimega appends to it.
Otherwise, minimega creates the file:

```minimega
plumb foo file:///tmp/minimega/foo.log
```

Give an absolute path after `file://`, as above, because minimega does not
use the files directory here.

## Copying a file between VMs

Because both ends can be guests, a pipe is a quick way to move a text file
between two VMs that share no network. On the receiver:

```bash
miniccc -pipe transfer > copy.txt
```

Then on the sender:

```bash
miniccc -pipe transfer < original.txt
```

When the sender finishes, the receiver does not exit, because `miniccc -pipe`
runs until its own standard input closes. When the copy is complete, end the
receiver with Ctrl-D.

The copy is line-oriented. Each line is one message, so a line longer than 1
MiB aborts the transfer. If the final line of the original has no trailing
newline, the pipe adds one. For binary data or large files, use `cc send` and
`cc recv` instead (see [Command and Control (cc)](cc.md)).

## See also

- [Command and Control (cc)](cc.md) for `cc exec` stream redirection and
  `miniccc -pipe`.
- [Command line and scripting](cli.md) for `minimega -pipe` and the command
  socket.
- References:
    - [`pipe`](../reference/minimega.md#pipe)
    - [`plumb`](../reference/minimega.md#plumb)
    - [`clear pipe`](../reference/minimega.md#clear-pipe)
    - [`clear plumb`](../reference/minimega.md#clear-plumb)
