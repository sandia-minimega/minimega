---
description: Connect VMs, processes, and minimega instances with named pipes and pipelines that work across a cluster.
---

# Plumbing with minimega


<a id="TOC_1."></a>

## Introduction

Plumbing is a facility in minimega to enable communication between VMs,
processes on guests or hosts, and instances of minimega. In short, it allows
"plumbing" communication pathways for any element of a minimega ecosystem.
Plumbing in minimega is similar in concept to unix pipes and the myriad other
IPC mechanisms available in many programming languages and operating systems.

minimega's plumber is designed to interact with unix command line tools and
provides a number of additional capabilities over unix pipes. The plumber
allows for uni- and multi-cast pipelines, supports fan-in (multiple pipe
inputs), message delivery modes for each pipe (broadcast, round-robin, random),
and *per-reader* pipelines called vias. The plumber is fully distributed, and
works seamlessly across instances of minimega and VMs. This means a VM on node
X can, without additional configuration, attach to a pipeline on node Y. VMs
and minimega instances can even read or write to pipes from other VMs.

<a id="TOC_2."></a>

## plumbing semantics

The minimega plumber provides two plumbing primitives - *pipes* and
*pipelines*. Pipes are I/O points, and support a number of delivery and
read/write options. Pipelines are compositions of pipes and external programs.

<a id="TOC_2.1."></a>

### pipes

Pipes are simply named I/O points, similar to a named pipe on a unix system.
minimega pipes exchange newline delimited messages as opposed to a byte stream
like unix pipes. By using messages, minimega pipes allow for any number of
readers and writers to a single named pipe. Messages are written and are
delivered to any attached readers according to that pipe's current mode. A
write does not wait for readers to attach: if no readers are present on the
pipe, the message is discarded. No buffering of messages takes place, so a
reader that is slow to take its messages slows down the writers of the pipe.
A reader on a different host does not slow down the writer, and its messages
wait in memory on that host.

Named pipes are also unique to the namespace they were created in, so it's safe
to reuse pipe names between experiments.

Pipes can be written to or read from on the minimega CLI, the host command
line, attached to miniccc processes via the `cc` API, and from the VM command
line via a miniccc switch. For example, we can read from a minimega pipe `foo`
on the command line:

```text
minimega -pipe foo
```

Invoking a pipe this way will block until standard in is closed. minimega then
exits once the daemon has taken every line it read from standard in, which
takes longer when a reader of the pipe is slow to take its messages.
It prints what others write to the pipe, not the lines it writes itself: those
go to the other readers of the pipe.
Let's write to the pipe now using the command line as well as the minimega CLI:

```text
echo "Hallo von minimega!" | minimega -pipe foo
```

And from the minimega cli:

```text
minimega$ pipe foo "Or would you rather use English?"
```

Meanwhile, back at our reader:

```text
minimega -pipe foo
Hallo von minimega!
Or would you rather use English?
```

This exact same method can be used across distributed instances of minimega -
simply attach to a named pipe as you would locally. You can even use pipes from
connected miniccc clients running on VMs:

```text
miniccc -pipe foo
```

It's also possible to directly attach named pipes to standard input, output, or
error streams on processes launched by the `cc` API, by specifying key/value
pairs on the `exec` and `background` commands:

```text
minimega$ cc exec stdin=foo my_program
minimega$ cc background stdin=foo stdout=bar my_program
```

miniccc sends the output of such a process to the pipe until the process has
exited. If the process leaves other processes behind that still have the output
open, miniccc closes the output 5 seconds later.

<a id="TOC_2.1.1."></a>

#### The pipe API

Named pipes are created on the first read, write, or mode selection on that
pipe. To list current pipes, use the `pipe` API:

```text
minimega$ pipe
name | mode        | readers | writers | via | last message
bar  | all         | 1       | 1       |     |
foo  | round-robin | 2       | 2       |     | a message!
```

Using the `pipe` API, you can set the delivery mode (explained in the next
section), write to a pipe, set vias (explained later), and delete pipes. When
deleting a pipe, all attached readers will be closed (and receive an EOF).

<a id="TOC_2.1.2."></a>

#### multiplexing

By default, messages written to a pipe will be delivered to all readers. There
are cases however, where you may want messages to be delivered to only one
reader, similar to a load balancer. minimega pipes support three message
delivery modes: all (the default one-to-many mode), round-robin, and random. In
round-robin and random modes, messages written to a pipe will be delivered to
exactly one reader (including distributed readers). A `minimega -pipe` process
that writes to the pipe is never the reader of its own messages.

To change the mode on a named pipe, use the `pipe` API:

```text
minimega$ pipe foo mode round-robin
```

<a id="TOC_2.1.3."></a>

#### vias

Vias are single-stage, external programs that are invoked for **every** read that
takes place on a named pipe. They are used in places where a value that is
written to a pipe needs to be transformed in some way for every reader that
message will be forwarded to. For example, say you want readers on pipe `foo`
to have a unique, normally distributed floating point value based on a mean
written to the pipe:

![via.png](via.png)

One approach would be to have the writer count the number of readers and
generate N unique values based on the mean to a pipe with round-robin delivery.
This is problematic as it requires the agent to check reader and pipe state at
every potential write. Instead, we can have the pipe use a via to generate
unique values for every reader automatically when a write occurs:

```text
minimega$ pipe foo via normal -stddev 5.0
```

In the above example, "normal" is a program that takes, on standard input, a
floating point value as a mean, and generates a single value on a normal
distribution with the given mean and standard deviation. When a value is
written to `foo`, minimega will invoke the "normal" program for every reader on
the pipe, sending unique values to each:

```text
# write a value to foo
echo "1.5" | minimega -pipe foo

# on node A
minimega -pipe foo
2.35

# on node B
minimega -pipe foo
3.44
```

<a id="TOC_2.2."></a>

### pipelines

minimega provides the `plumb` API for creating pipelines of external processes
and named pipes. Pipelines are constructed similar to unix pipelines, and
follow the same basic semantics such as cascading standard I/O and signaling
pipeline stages with EOF. However, minimega pipes are message-based and
consume and emit newline delimited messages. Additionally, pipes support
multiple readers and writers and delivery modes, so it's possible to construct
arbitrary topologies of pipelines using multiple linear pipelines with the
`plumb` API.

For example, let's construct a simple, linear pipeline with the unix program "sed":

```text
minimega$ plumb foo "sed -u s/foo/moo/" bar
minimega$ plumb
pipeline
foo sed -u s/foo/moo/ bar

minimega$ pipe foo "the cow says foo"

minimega$ pipe
name | mode | readers | writers | via | last message
bar  | all  | 0       | 1       |     | the cow says moo
foo  | all  | 1       | 0       |     | the cow says foo
```

In this example, we created a pipeline starting with a named pipe `foo`, then
to an external process "sed -u s/foo/moo", and finally back to a named pipe
`bar`. The plumber creates the pipeline, and starts any external processes. We
can then write to the named pipe `foo` and see the result with the `pipe` API.
In this example, all readers on `foo` would see the original message, and all
readers on `bar` will see the message as modified by "sed".

Also in this example, the pipeline stays running until one of the pipeline
stages is closed. We can shutdown the entire pipeline using the minimega CLI
either by clearing the plumber, or by simply closing the first pipe in the
pipeline, `foo`:

```text
minimega$ plumb foo "sed s/foo/moo/" bar

minimega$ plumb
pipeline
foo sed s/foo/moo/ bar

minimega$ clear pipe foo
minimega$ plumb
minimega$
```

Named pipes in pipelines are distributed as usual, but external programs are
invoked on the machine where the command is issued. This means that if you
start a pipeline that uses `sed` and writes to pipeline `foo` on node X, the
`sed` process will be launched only on node X, but readers anywhere in the
experiment can read the value written to `foo`.
