---
description: Learn minimega in a hands-on course that builds one experiment, two VMs joined by a router, and then extends it one feature at a time.
---

# Miniclass

Miniclass is the minimega training course. It teaches minimega by building one
experiment end to end and then extending it, one feature at a time. Every
chapter targets the current minimega release, and most end with a script that
you can download. Chapters 1, 10, and 22 have none.

The course has three parts:

- Part I, Getting started, is the 101. It installs minimega, builds VM images,
  and builds the running example, a two-VM network joined by a router. Then it
  adds command and control, saves and replays the experiment, and shows how to
  troubleshoot it. Read it in order, because each chapter assumes the one
  before.
- Part II, Going deeper, is a set of feature labs that extend the same
  experiment: background traffic, packet capture and mirrors, VNC recording and
  scripting, runtime changes to running VMs, plumbing, and namespaces. Read
  these in any order after Part I.
- Part III, Other guest types and scale, covers containers, Android VMs,
  specialty KVM guests, multi-host clusters, automation through the Python
  bindings, and testing and contributing.

An instructor syllabus at the end of the course sequences the chapters into a
one-day or two-day class.

## Prerequisites

- A Linux host with hardware virtualization, or a VM with nested
  virtualization enabled. See the
  [installation guide](../../articles/installing.md) for the full list of
  requirements and packages.
- Root access on that host, because minimega runs as root to manage kernel
  modules, bridges, and virtual machines.
- About 20 GB of free disk for the images that you build during the course.

## Conventions

The interactive prompt of minimega shows the active namespace, for example
`minimega[minimega]$` or `minimega[sandwich]$`. Part I shortens it to
`minimega$`, and later chapters show the full prompt where the namespace
matters. In a block that also shows output, a command that you type in a host
shell starts with `$`. A block that holds only commands has no prompt, unless
the prompt names the namespace.

Downloadable command scripts use the `.mm` extension. Chapter 21 uses `.py`,
and chapter 13 also has a `.kb` file. You can run the `.mm` scripts with
`minimega -e read <file>` or from the prompt with `read <file>`.

## The historical miniclass

An earlier, self-paced course of the same name was written for minimega 2.x.
It is preserved unmodified under
[Legacy → Historical miniclass](../../legacy/miniclass/index.md).
