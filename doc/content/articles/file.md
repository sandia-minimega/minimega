---
description: Transfer files between minimega nodes with iomeshage, through the file API or a prefix on a file name in any command.
---

# File management

minimega serves a directory of files to every node in a mesh through iomeshage,
a transfer layer built on the same meshage protocol that carries commands
between nodes. A node that needs an image, a kernel, or a container tarball
asks the mesh for it by name. It receives the file, in parts, from any node
that already has it, which can be faster than copying from a single source.

You need iomeshage on any [cluster](cluster.md). On a single node, you need it
for the `file:` and `tar:` prefixes and for the `disk` API, which resolves
relative paths against the same directory. [Running minimega](running.md)
describes the startup flags.

## The files directory

Everything iomeshage can see lives under the directory given by `-filepath`,
`/tmp/minimega/files` by default. If you move minimega's base directory with
`-base` and do not set `-filepath`, the files directory follows it to
`<base>/files`. Paths in `file` commands, the `disk` API, and the prefixes are
relative to this directory. Permissions on transferred files are preserved.

## The file API

`file list` shows what the local node serves. With no arguments, it lists the
top of the files directory. Give a path to list a subdirectory, add `recursive`
to descend, or use a glob:

```minimega
minimega$ file list
host | dir   | name              | size      | modified
mm1  | <dir> | miniccc_responses | 4096      | 2026-09-14T10:02:11Z
mm1  |       | miniccc.kernel    | 7815424   | 2026-09-12T16:40:03Z
mm1  |       | miniccc.initrd    | 141852672 | 2026-09-12T16:40:09Z
minimega$ file list images recursive
minimega$ file list *.qc2
```

When minimega runs with `-hashfiles`, `file list` adds a `hash` column.

`file get` transfers a file, a glob, or a whole directory to the local files
directory, and returns as soon as the transfer is queued. If the file already
exists locally, the command returns immediately without a transfer. On a mesh
of one node, the command does nothing. `file status` shows transfers in
flight:

```minimega
minimega$ file get bigfile.qc2
minimega$ file status
host | filename     | tempdir                                    | completed | queued
mm1  | bigfile.qc2  | /tmp/minimega/files/transfer_mm1_442933642 | 65/103    | false
```

The parts go into one temporary file, which is moved into place when every part
has arrived. A transfer therefore needs about as much free space as the file
itself. With `-headnode`, replacing a local copy needs space for both copies
until the new one is in place.

When the node that serves the file reports its size, `file get` reserves the
space before it returns, and fails with a `no space left on device` error if the
file does not fit. For a directory or a glob, it reserves the space one file at
a time, so the files before the one that does not fit are still transferred. If
the serving node runs an older version that does not report the size, or if the
file system cannot reserve space, a full disk fails the transfer later.

minimega logs a transfer that fails after `file get` returns. Commands that wait
for the file, such as `vm launch`, report the error.

`file delete` removes a file, a glob, or a whole directory from the local node.
`file stream` returns the contents of a file in parts as successive responses,
without writing anything to disk, and blocks until the last part. It is meant
for programs that talk to minimega over the command socket or the Python
bindings, not for interactive use.

```minimega
file delete *.iso
file stream miniccc.kernel
```

Transfers are always pulls. To put a file on another node, tell that node to
fetch it:

```minimega
mesh send mm2 file get bigfile.qc2
```

## Same name, different content

iomeshage identifies a file by its path under the files directory. If two
nodes each serve a `base.qc2` with different content, which one a third
node receives for `file get base.qc2` is undefined. Two startup flags fix
that:

- `-hashfiles` makes every node hash its files in the background. When a file
  is requested, the nodes compare hashes. If the copies on the mesh differ,
  the one with the newest modification time wins. A file is hashed once it has
  gone a couple of seconds without changing, so a large file being copied into the
  files directory is hashed once, when the copy finishes. Until then the file
  has no hash (the `hash` column of `file list` is empty).
- `-headnode <host>` names a node whose copies take precedence. A `file get`
  then compares the hash of the local copy with the hash of the head node. If
  they differ or the local copy is missing, it fetches from the head node. If
  the head node does not have the file, it keeps the local copy when one
  exists, and otherwise the normal search happens.

!!! warning
    `-headnode` requires `-hashfiles` on every node. Without `-hashfiles`,
    `file get` does not compare hashes. It fetches the file from the first node
    that answers and overwrites any local copy.

Add new and updated files on the head node, and run every node with both
flags. `deploy launch` starts the remote nodes with `-headnode` set to the
deploying host and passes them the other flags of that host. A cluster that you
deploy from a node started with `-hashfiles` therefore gets both flags.

## Fetching files inline

Two prefixes let any command that takes a path fetch the file first. Unlike
`file get`, they block until the transfer completes and then substitute the
local path.

### file:

```minimega
minimega$ vm config disks file:role.qc2
minimega$ vm config disks
[/tmp/minimega/files/role.qc2]
```

A qcow2 image with a backing file pulls its backing chain as well. `file:`
paths tab-complete across the mesh.

### tar:

`tar:` fetches a tarball and unpacks it, which is the usual way to distribute
a container filesystem:

```minimega
minimega$ vm config filesystem tar:minicccfs.tar.gz
minimega$ vm config filesystem
/tmp/minimega/files/minicccfs
```

The tarball must contain exactly one top-level directory, because that
directory becomes the filesystem path.

In a namespace, each host that launches containers with a `tar:` filesystem
fetches and extracts the tarball itself before launching them, so the tarball
only needs to exist on one node in the mesh (or, outside of the files
directory, at the same path on every host). A host that already has the
extracted directory uses it as is, and a host that already has the tarball
does not fetch it again. To use a changed tarball, delete the extracted
directory on every host. Also delete the old tarball on every host that does
not have the changed tarball. minimega remembers which tarball it extracted
until it restarts: after a restart, run the `tar:` command again before
launching containers on other hosts.

### http:// and https://

The preprocessor also changes an argument that starts with `http://` or
`https://`. It replaces the URL with the path of the URL in the files directory.
If no node has a file at that path, minimega downloads the URL to that path
first. To give a URL to a command such as `cc exec curl`, put
`.preprocess false` before the command, or leave the scheme off.

## See also

- [Cluster setup](cluster.md)
- [Running minimega](running.md) for `-filepath`, `-hashfiles`, and `-headnode`
- [Disk images and the disk API](disk-images.md)
- [Building images with vmbetter](vmbetter.md) for producing the tarballs `tar:` expects
- Reference:
    - [`file`](../reference/minimega.md#file)
