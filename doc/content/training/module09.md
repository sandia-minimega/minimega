# Plumbing it all together

> How to use miniplumber to send out-of-band communication

<a id="TOC_1."></a>

## Introduction

When conducting experiments with a virtualized environment, it is important to consider how the environment itself is impacting the experiment.

For example, if you are trying to measure the throughput on the network while simultaneously issuing commands across the same network, this could potentially impact the results.

One option is to separate the experiment plane from the management plane, but this may not always be possible.

minimega provides another tool for isolating commands within an experiment: an out-of-band message service called "miniplumber"

<a id="TOC_2."></a>

## miniplumber

- Enable communication between VMs, processes on guests or hosts, and instances of minimega.

- Allows "plumbing" communication pathways for any element of a minimega ecosystem.

- Similar in concept to unix pipes and other OS inter-process communication  mechanisms.

- fully distributed, and works seamlessly across instances of minimega and VMs.

    -  a VM on node X can, without additional configuration, attach to a pipeline on node Y.

- VMs and minimega instances can even read or write to pipes from other VMs.

<a id="TOC_3."></a>

##

miniplumber is designed to interact with unix command line tools and provides a number of additional capabilities over unix pipes:

- uni- and multi-cast pipelines

- supports fan-in (multiple pipe inputs)

- message delivery modes for each pipe (broadcast, round-robin, random)

- per-reader pipelines called vias.

<a id="TOC_4."></a>

## plumbing semantics

The minimega plumber provides two plumbing primitives

- pipes

    -  I/O points
    -  support a number of delivery and read/write options

- pipelines

    -  compositions of pipes and external programs

<a id="TOC_5."></a>

## pipes

- Pipes are simply named I/O points, similar to a named pipe on a unix system.

    -  pipes use newline delimited messages (as opposed to byte streams like unix.)
    -  This allows for any number of readers and writers to a single named pipe.

- Messages are written and delivered to any attached readers according to that pipe's current mode.
- Message writes are non-blocking

    -  if no readers are present on the pipe, the message is discarded.
    -  No buffering of messages takes place.

- Named pipes are unique to the namespace they were created in

    -  safe to reuse pipe names between experiments.

<a id="TOC_6."></a>

## pipes I/O

Pipes can be written to or read from

- on the minimega CLI
- the host command line
- attached to miniccc processes via the cc API
- the VM command line via a miniccc switch.

For example, we can read from a minimega pipe foo on the command line:

```text
$ minimega -pipe foo
```

Note: Invoking a pipe this way will block until standard in is closed.

<a id="TOC_7."></a>

## pipes examples

Let's write to the pipe now using the command line as well as the minimega CLI:

```text
$ echo "Hallo von minimega!" | minimega -pipe foo
```

And from the minimega cli:

```text
miniemga$ pipe foo "Or would you rather use English?"
```

Meanwhile, back at our reader:

```text
$ minimega -pipe foo
Hallo von minimega!
Or would you rather use English?
```

This exact same method can be used across distributed instances of minimega - simply attach to a named pipe as you would locally.

<a id="TOC_8."></a>

## pipes examples (continued)

You can even use pipes from connected miniccc clients running on VMs:

```text
$ miniccc -pipe foo
```

It's also possible to directly attach named pipes to standard input, output, or error streams on processes launched by the cc API, by specifying key/value pairs on the exec and background commands:

```text
minimega$ cc exec stdin=foo my_program
minimega$ cc background stdin=foo stdout=bar my_program
```

<a id="TOC_9."></a>

## The pipe API

Named pipes are created on the first read, write, or mode selection on that pipe. To list current pipes, use the pipe API:

```text
minimega$ pipe
name | mode        | readers | writers | via | last message
bar  | all         | 1       | 1       |     |
foo  | round-robin | 2       | 2       |     | a message!
```

Using the pipe API, you can set the delivery mode (explained in the next section), write to a pipe, set vias (explained later), and delete pipes.

When deleting a pipe, all attached readers will be closed (and receive an EOF).

<a id="TOC_10."></a>

## multiplexing

By default, messages written to a pipe will be delivered to all readers.

There are cases however, where you may want messages to be delivered to only one reader, similar to a load balancer.

minimega pipes support three message delivery modes:

- all (the default one-to-many mode)
- round-robin
- random

In round-robin and random modes, messages written to a pipe will be delivered to exactly one reader (including distributed readers).

To change the mode on a named pipe, use the pipe API:

```text
minimega$ pipe foo mode round-robin
```

<a id="TOC_11."></a>

## vias

- Single-stage, external programs
- invoked for every read that takes place on a named pipe.
- used in places where a value that is written to a pipe needs to be transformed in some way for every reader that message will be forwarded to.

For example, say you want readers on pipe foo to have a unique, normally distributed floating point value based on a mean written to the pipe:

![plumber.png](module09_content/plumber.png)

<a id="TOC_12."></a>

## vias

One approach would be to have the writer count the number of readers and generate N unique values based on the mean to a pipe with round-robin delivery.

This is problematic as it requires the agent to check reader and pipe state at every potential write.

Instead, we can have the pipe use a via to generate unique values for every reader automatically when a write occurs:

```text
minimega$ pipe foo via "normal -stddev 5.0"
```

In the above example, "normal" is a program that takes, on standard input, a floating point value as a mean, and generates a single value on a normal distribution with the given mean and standard deviation.

<a id="TOC_13."></a>

## vias

When a value is written to foo, minimega will invoke the "normal" program for every reader on the pipe, sending unique values to each:

```text
# write a value to foo
echo "1.5" | minimega -pipe foo

# on node A
$ minimega -pipe foo
2.35

# on node B
$ minimega -pipe foo
3.44
```

<a id="TOC_14."></a>

## pipelines

minimega provides the plumb API for creating pipelines of external processes and named pipes.

Pipelines are constructed similar to unix pipelines, and follow the same basic semantics such as cascading standard I/O and signaling pipeline stages with EOF.

However, minimega pipes are message-based and consume and emit newline delimited messages.

Additionally, pipes support multiple readers and writers and delivery modes, so it's possible to construct arbitrary topologies of pipelines using multiple linear pipelines with the plumb API.

<a id="TOC_15."></a>

## pipelines examples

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

<a id="TOC_16."></a>

##

In this example, we created a pipeline

1. starting with a named pipe foo

2. then to an external process "sed -u s/foo/moo"

3. and finally back to a named pipe bar.

The plumber creates the pipeline, and starts any external processes.

We can then write to the named pipe foo and see the result with the pipe API.

All readers on foo would see the original message, and all readers on bar will see the message as modified by "sed".

<a id="TOC_17."></a>

##

Also in this example, the pipeline stays running until its last stage ends.

We can shutdown the entire pipeline using the minimega CLI by clearing the plumber. We can also simply close the first pipe in the pipeline, foo, and the pipeline ends when the later stages finish their work:

```text
minimega$ plumb foo "sed s/foo/moo/" bar

minimega$ plumb
pipeline
foo sed s/foo/moo/ bar

minimega$ clear pipe foo
minimega$ plumb
minimega$
```

<a id="TOC_18."></a>

##

Named pipes in pipelines are distributed as usual, but external programs are invoked on the machine where the command is issued.

This means that if you start a pipeline that uses sed and writes to pipeline foo on node X, the sed process will be launched only on node X, but readers anywhere in the experiment can read the value written to foo.

<a id="TOC_19."></a>

## Next up…

[Module 10: VNC](module10.md)
