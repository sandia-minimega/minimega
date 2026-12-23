---
description: The historical miniclass of 2016 to 2018, kept for reference, with the seven modules that remain and the reason for each.
---

# Historical miniclass

This self-paced course was recovered from the former Sandia minimega website.
It was written between 2016 and 2018 for minimega 2.2 through 2.7, Ubuntu
16.04, Python 2, and third-party tools that have changed since. It is kept for
reference only and is not maintained.

The current training course is the [miniclass](../../training/miniclass/index.md),
and the current reference material is in the user guides linked from the
[documentation home page](../../index.md). Where this course conflicts with
them or with the generated [API reference](../../reference/minimega.md), use
the current pages.

## What is kept and why

The original course had 52 modules. Everything in them that was still true is
now in the current user guides and the current course, and the modules that
duplicated a current page were removed. Git history has every original page.
The seven modules below remain because no current page covers what they
describe, usually because the software or the workflow is obsolete.

| Module | Why it is kept |
|---|---|
| [Module 1 - Installing A Base OS](module-01.md) | A walkthrough of the Ubuntu Server 16.04 installer, with screenshots. |
| [Module 5 - Starting and Stopping Minimega](module-05.md) | Starting and stopping minimega with a launch script and tmux, before the packages and the systemd unit. |
| [Module 7 - File Transfer](module-07.md) | Host-side file transfer tools (scp, rsync, WinSCP) for moving images to a host. |
| [Module 13 - Building a VM with virtualbox](module-13.md) | Building a guest in VirtualBox and exporting it for minimega. |
| [Module 25 - Xvesa Issues](module-25.md) | Display fixes for TinyCore Linux guests. |
| [Module 38 - Guacamole VNC Management](module-38.md) | Per-user VNC access through Apache Guacamole. |
| [Module 43 - Physical to Virtual](module-43.md) | Converting physical machines with Clonezilla and VMware Converter. |

The material of the removed modules is now in these pages:

- Host preparation, nested virtualization, kernel modules: [Installation](../../articles/installing.md).
- Starting VMs, multiple VMs, pausing, scripting: [VM lifecycle](../../articles/vm-lifecycle.md) and [Command line and scripting](../../articles/cli.md).
- Building images, injecting files, QMP: [Building images with vmbetter](../../articles/vmbetter.md), [Disk images and the disk API](../../articles/disk-images.md), [Virtual machine types](../../articles/vmtypes.md).
- Windows guests and miniccc: [Windows guests](../../articles/windows.md) and [Command and control](../../articles/cc.md).
- Static addressing, dnsmasq, taps and bridges, NAT, VLAN aliases: [Host networking](../../articles/networking.md).
- minirouter and the large OSPF example: [Routing with minirouter](../../articles/router.md).
- Containers, TPM, copy and paste: [Virtual machine types](../../articles/vmtypes.md).
- Plumbing: [Plumbing](../../articles/plumbing.md).
- Multiple nodes and meshage: [Cluster setup](../../articles/cluster.md).
- VNC recording, playback, scripting, vncdrone: [VNC](../../articles/vnc.md).
- Network capture: [Capture and instrumentation](../../articles/capture.md).
- Troubleshooting: [Troubleshooting](../../articles/troubleshooting.md).
- Namespaces, Python bindings, minitest, contributing: [Namespaces](../../articles/namespaces.md), [Python API](../../articles/python.md), [minitest](../../articles/minitest.md), [Contributing](../../articles/contributing.md).

Module 24 (VyOS) was never recovered, and modules 47 and 48 never existed on
the original site.
