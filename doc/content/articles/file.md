---
description: Transfer files between minimega nodes with iomeshage, through the file API or a prefix on a file name in any command.
---

# File transfer with minimega


<a id="TOC_1."></a>

## Introduction

This tutorial illustrates iomeshage, the meshage-based file transfer layer
provided by minimega. iomeshage is a distributed file transfer layer that
provides a means to very quickly copy files between minimega nodes. By
leveraging minimega's meshage message passing protocol, iomeshage can exceed
transfer speeds obtained with one-to-one copying.

<a id="TOC_2."></a>

## Overview

There are two ways to use iomeshage - through the `file` API and via an inline
`file:` prefix available anywhere on the command line. In order for iomeshage
to locate files on remote nodes, the files must be located in the `filepath`
directory provided to minimega (by default `/tmp/minimega/files`).

iomeshage supports transferring single files, globs (wildcard files such as
`foo*`), and entire directories. Permissions on transferred files are preserved.

By default, iomeshage uses filenames, including the file path, as the unique
identifier for files. This identification scheme can lead to undefined behavior
when, for example, two nodes have a file `foo` that each contains different
content.

One option for preventing this undefined behavior is to enable the `-hashfiles`
option when starting minimega. This option enables the automatic generation of
file hashes in the background for each file in the `filepath` directory. When
enabled, the file hashes are compared to detect files with the same name across
the mesh but with different content. When `file get` is called on such a file,
minimega examines the timestamps of each copy of the file on the mesh; minimega
will then transfer the file with the newest timestamp.

A file is hashed once it has gone a couple of seconds without changing, so a
large file being copied into the `filepath` directory is hashed once, when the
copy finishes. Until then the file has no hash (the `hash` column of `file list`
is empty).

Another option for preventing this undefined behavior is to set the `-headnode`
option when starting minimega. When all the nodes in a mesh are configured to
use a single node as the head node, files on the head node will always be the
files transferred to other nodes in the mesh. However, having a file requested
using `file get` not present on the head node will still lead to undefined
behavior if there are multiple versions of the file, so any new or updated files
should always be added to the defined head node when using the `-headnode`
setting.

Combining these two options is highly recommended. With `-headnode` set and
`-hashfiles` enabled, nodes on the mesh will automatically be able to detect
that a different version of a file is present on the head node and will
automatically transfer it.

When minimega is deployed using `deploy launch`, the node the deploy command is
run from is considered the head node. Therefore, the `-headnode` flag is
automatically set for the deployed nodes. If the head node was started with
`-hashfiles` enabled, that would also propagate to the deployed nodes.

<a id="TOC_2.1."></a>

### `file` API

iomeshage can be invoked using the `file` API on any node. It doesn't matter
which remote node the file is on, so long as it exists on at least one node.
For example, to find and transfer a file `foo` to the requesting node's
`filepath` directory:

```text
file get foo
```

If the file exists, the command will return with no error. The `file` API is
non-blocking - it will return immediately and enqueue the file transfer.

Parts are written directly into a temporary file that is moved into place once
every part arrives, so a transfer needs about as much free space as the file
itself. Replacing an existing file in `-headnode` mode needs room for both
copies until the new one is moved into place. When the node serving the file
reports its size (older versions do not), `file get` reserves the space
before it returns and fails with a "no space left on device" error if the file
will not fit. For a directory or glob, files are reserved one at a time, so the
files before the one that does not fit are still transferred. If the serving
node does not report the size, or the file system cannot reserve space, a full
disk fails the transfer later. A transfer that fails after `file get` returns
is logged, and commands that wait for the file, such as `vm launch`, report the
error. To see the status of existing file transfers, use the
`file status` API:

```text
minimega$ file get bigfile
minimega$ file status
host  | Filename | Temporary directory                        | Completed parts | Queued
foo   | bigfile  | /tmp/minimega/files/transfer_foo_442933642 | 65/103          | false
```

You can also list and delete files using the `file` API:

```text
minimega$ file list
host  | dir | name    | size
foo   |     | bigfile | 1073741824
minimega$ file delete bigfile
minimega$ file list
minimega$
```

File transfers are always done by 'pulling' the file to the requesting node.
There is no way to transfer a file to a remote node directly. In such cases,
you will need to tell the remote node to pull the file using the `mesh` API.
For example, to have remote node `foo` pull a file `bar` from the mesh:

```text
mesh send foo file get bar
```

<a id="TOC_2.2."></a>

### `file:` prefix

iomeshage can also be invoked anywhere on the command line by prefixing the
file you want to transfer to the local node with `file:`. For example, if a
remote node has a file `foo.qcow2`, and you want to use it locally as a disk
image:

```text
vm config disk file:foo.qcow2
```

This will transfer the file `foo.qcow2` to the local node, and block until the
file transfer is complete. Once complete, the path will be replaced with local
reference to the file:

```text
minimega$ vm config disk file:foo.qcow2
minimega$ vm config disk
[/tmp/minimega/files/foo.qcow2]
minimega$
```

Additionally, `file:` can by tab completed across the mesh in the same way as
bash.

<a id="TOC_2.3."></a>

### tar: prefix

The `tar:` prefix fetches and untars tarballs via meshage, typically for use as
a container filesystem:

```text
minimega$ vm config filesystem tar:containerfs.tar.gz
minimega$ vm config filesystem
[/tmp/minimega/files/containerfs]
minimega$
```

If the tarball contains more than a single top-level directory, it will return
an error since the filesystem path is set to the top-level directory inside the
tarball. If the tarball resides outside of the iomeshage directory, minimega
will still untar the tarball if it exists on the local node running the
container to the same directory where the tarball resides.

<a id="TOC_2.4."></a>

### http://, https:// prefix

Similar to the `file:` prefix, an HTTP(s) URL can be supplied anywhere minimega
expects a file on disk. minimega will block while it downloads the file to the
iomeshage directory. If the file already exists in iomeshage (on any node), the
iomeshage version will be fetched instead of requesting the file from the URL.
For example, to create a VM based on an Ubuntu cloud image:

```text
minimega$ vm config disk https://uec-images.ubuntu.com/releases/14.04/release/ubuntu-14.04-server-cloudimg-amd64-disk1.img
minimega$ vm config disk
[/tmp/minimega/files/releases/14.04/release/ubuntu-14.04-server-cloudimg-amd64-disk1.img]
minimega$ file list
dir   | name              | size
<dir> | miniccc_responses | 40
<dir> | releases          | 60
minimega$ file list releases
dir   | name  | size
<dir> | 14.04 | 60
minimega$ file list releases/14.04
dir   | name    | size
<dir> | release | 60
minimega$ file list releases/14.04/release/
dir  | name                                         | size
     | ubuntu-14.04-server-cloudimg-amd64-disk1.img | 259785216
```
