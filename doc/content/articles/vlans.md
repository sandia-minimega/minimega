---
description: Use names in place of VLAN numbers, let minimega allocate the VLANs, and set the range that a namespace uses.
---

# VLAN Aliases


<a id="TOC_1."></a>

## Introduction

Since version 2.3, minimega supports automatic VLAN allocation and aliasing.
Previously, users would have to specify and manage VLANs by hand (e.g. DMZ =
VLAN 100). Now, minimega assigns VLANs automatically via aliases:

```text
minimega$ vm config net DMZ
minimega$ vm config net
[DMZ (2)]
```

<a id="TOC_1.1."></a>

### vlans API

In the above example, minimega automatically assigned VLAN 2 to the alias
`DMZ`. You may inspect the current VLAN assignments using the `vlans` API:

```text
minimega$ vlans
namespace | alias | vlan
          | DMZ   | 2
```

Here we can clearly see that DMZ is assigned to VLAN 2 in the default
namespace. VLAN aliases are namespace-specific. This means that you may reuse
the same aliases across experiments and they will be assigned to distinct
VLANS:

```text
minimega$ namespace dev
minimega[dev]$ vm config net DMZ
minimega[dev]$ vlans
namespace | alias | vlan
dev       | DMZ   | 3
minimega[dev]$ clear namespace
minimega$ vlans
namespace | alias | vlan
          | DMZ   | 2
dev       | DMZ   | 3
```

As shown above, the `vlans` API only prints aliases for the current namespace,
if one is active.

If users wish to alias VLANs across namespace boundaries, they may use the
following syntax:

```text
minimega$ namespace dev2
minimega[dev2]$ vm config net dev//DMZ
minimega[dev2]$ vm config net
[dev//DMZ (3)]
```

By default, minimega starts assigning VLANs from VLAN 2. If users wish to
restrict the range of VLANs that minimega allocates from, they may do using the
`vlans range` API:

```text
minimega[dev2]$ vlans range 100 200
```

Now, aliases for dev2 will be restricted to [100, 200). minimega ensures that
VLAN ranges for different namespaces do not overlap. Calling `vlans range`
without any arguments will display the user-specified ranges.

The range of the default namespace can cover the range of another namespace.
minimega skips the VLANs of the other range when it assigns a VLAN from the
default range.

Sometimes, experiments require that some aliases map to specific VLANs. To fix
the `DMZ` alias to VLAN 999, use the `vlans add` API:

```text
minimega[dev2]$ vlans add DMZ 999
minimega[dev2]$ vlan
namespace | alias | vlan
dev2      | DMZ   | 999
```

Do not use a number as an alias. minimega always reads a number as a VLAN, so
after `vlans add 200 300`, `200` still means VLAN 200. minimega logs a warning
for such an alias.

VLANs may become blacklisted if users use the directly:

```text
minimega[dev2]$ vm config net 222
2016/03/11 08:18:33 WARN vlans.go:279: Blacklisting manually specified VLAN 222
```

A blacklisted VLAN will not be used by minimega when assigning a VLAN to a new
alias because minimega assumes that the user is doing something special with
that VLAN. Users may also use this feature to blacklist VLANs by hand:

```text
minimega[dev2]$ vlans blacklist 333
```

To remove one VLAN from the blacklist, use the `clear vlans blacklist` API with
the VLAN ID:

```text
minimega[dev2]$ clear vlans blacklist 333
```

The command fails if the VLAN is not blacklisted or in use. The command checks
the VMs on this node and on the hosts in each namespace that this node knows
about. It checks VM configurations, saved VM configurations, queued and
launching VMs, and host taps on this node only. Kill and flush those VMs and
clear those configurations first. While the command runs, other commands on
this node cannot use the VLAN. The blacklist is local to each node.

The command also fails if a host in one of those namespaces does not return its
VMs. If a host left the mesh, remove it from each namespace that contains it
with `ns del-hosts`. For example, to remove `node5` from the `dev2` namespace:

```text
minimega[dev2]$ ns del-hosts node5
```

The command cannot stop commands on other hosts. A host can connect a VM to the
VLAN after it returns its VMs. Do not use the VLAN on other hosts while the
command runs.

<a id="TOC_1.2."></a>

### clear vlans API

The `clear vlans` API is used to delete aliases. When run with no arguments, it
will clear all the aliases for the active namespace. When run with `all`, it
will clear all state regarding VLAN aliases across all namespaces on this node,
including the blacklisted VLANs. The command does not run on other hosts, and
it does not check whether a VM uses a VLAN, so kill those VMs first. Only
`clear vlans blacklist` checks for VMs. When called with another argument,
`clear vlans` will only clear aliases whose prefix matches the supplied
argument:

```text
minimega[dev3]$ vlan
namespace | alias    | vlan
dev3      | DMZ      | 1000
dev3      | EXTERN_1 | 100
dev3      | EXTERN_2 | 200
dev3      | EXTERN_3 | 300
minimega[dev3]$ clear vlans EXTERN
minimega[dev3]$ vlan
namespace | alias | vlan
dev3      | DMZ   | 1000
```

With no arguments, `clear vlans` also removes the range of the active namespace.
With `all`, it removes the ranges of all namespaces. The range of the default
namespace goes back to the value of `-vlanrange`.

<a id="TOC_1.3."></a>

### Other APIs

In the above examples, we showed how VLAN aliases work with the `vm config net`
API. VLAN aliases should be supported everywhere that accepts a VLAN such as
`tap` and `vm net`.

If you're unsure of the available aliases, you may try tab completion for any
VLAN field.

<a id="TOC_1.4."></a>

### Tracking VLAN aliases

namespaces assumes that the user issues commands to the head node and that
commands may be broadcasted to a cluster of nodes. To prevent total state loss
if the head node were to crash, minimega broadcasts VLAN alias assignments. If
the alias belongs to a namespace, the assignment in only broadcast to the nodes
that are part of the namespace. Otherwise, all nodes receive the update.
