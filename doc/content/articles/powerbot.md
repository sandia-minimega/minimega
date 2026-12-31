---
description: Turn cluster nodes on and off, or cycle their power, with powerbot over IPMI or through networked power distribution units (PDUs).
---

# powerbot

powerbot turns cluster nodes on and off, so that you can reboot nodes without
walking to the rack. It speaks IPMI through `ipmitool` and drives networked
power distribution units (PDUs) over their telnet interfaces. It also
understands the node range syntax of minimega, so `powerbot cycle ccc[1-10]`
reboots ten netbooted nodes at once.

powerbot was written for the hardware used at Sandia, so it supports Tripp Lite
and Server Tech PDUs, and any node with an IPMI controller. Adding a PDU type
is a small Go change, see [Adding a PDU type](#adding-a-pdu-type).

## Usage

```text
powerbot on <nodelist>
powerbot off <nodelist>
powerbot cycle <nodelist>
powerbot status <nodelist>   # not implemented for Tripp Lite outlets
powerbot temp <nodelist>     # IPMI only: temperature sensors
powerbot info <nodelist>     # IPMI only: full sensor list
powerbot                     # status of every configured node
```

Node lists use the range syntax from the rest of minimega: `ccc1`,
`ccc[1-10]`, or `ccc[1-3,7,10-12]`. The prefix must match the `prefix` line of
the configuration file.

If a node has IPMI columns in the configuration, powerbot tries IPMI first for
that node. If IPMI is not configured or the `ipmitool` call fails, powerbot
falls back to the PDU outlet of the node. `temp` and `info` work only over
IPMI, so powerbot skips nodes without IPMI and gives a message.

If a PDU is unreachable, or a node has neither a PDU outlet nor working IPMI,
powerbot logs the error, continues with the other nodes, and exits with
status 1.

| Flag | Default | Purpose |
|---|---|---|
| `-config` | `/etc/powerbot.conf` | Configuration file. |
| `-pdu` | `false` | Skip IPMI and use the PDU for every node. |
| `-level`, `-logfile`, `-v` | `error`, none, `true` | Logging. powerbot also logs to syslog under the tag `powerbot`. |

## Installation

The packages and the Docker image install the binary as
`/opt/minimega/bin/powerbot`, and a source build puts it in `bin/powerbot`.
IPMI needs `ipmitool` installed on the machine that runs powerbot.

Write the configuration to `/etc/powerbot.conf` or point `-config` at it. Two
examples ship in the repository: `cmd/powerbot/powerbot.conf` (Tripp Lite plus
IPMI) and `cmd/powerbot/servertech.conf`. The first is reproduced here:

```text
# Prefix for your nodes. Sorry, need this for ranges
prefix	ccc

# device specification
# device	<name>	<type>	<host>	<port>	<username>	<password>
device	p1	tripplite	pdu 5214	localadmin	localadmin

# IPMI: path to ipmitool - uncomment if a path needs to be specified
# ipmi <path/to/ipmitool>

#  node listing  ##     PDU     ##             IPMI                ##
# node <nodename> <pdu> <outlet> [<IP Address> <Username> <Password>]
#                ##             ##                                 ##
node ccc1  p1 4
node ccc2  p1 5
node ccc3  p1 6
node ccc4  p1 7
node ccc5  p1 9
node ccc6  p1 10 172.17.1.6 ipmi1 miniMEGA
node ccc7  p1 11 172.17.1.7 ipmi1 miniMEGA
node ccc8  p1 12 172.17.1.8 ipmi1 miniMEGA
node ccc9  p1 13
node ccc10 p1 14
node ccc11 p1 15
node ccc12 p1 17
node ccc13 p1 18
node ccc14 p1 19
node ccc15 NA NA 172.17.1.15 ipmi1 miniMEGA
node ccc16 NA NA 172.17.1.16 ipmi1 miniMEGA
node ccc17 NA NA 172.17.1.17 ipmi1 miniMEGA
node ccc18 NA NA 172.17.1.18 ipmi1 miniMEGA
node ccc19 NA NA 172.17.1.19 ipmi1 miniMEGA
```

## Configuration file

Each line starts with a keyword, and whitespace separates the fields. powerbot
ignores blank lines and `#` comments.

- `prefix <string>`: the part of every hostname before the number. With
  `prefix ccc`, the nodes are `ccc1`, `ccc2`, and so on. A file has one prefix,
  so to control a second cluster, write a second file and pass `-config`.
- `device <name> <type> <host> <port> <username> <password>`: one PDU. The name
  is internal to powerbot, and the type is `tripplite` or `servertech` (see
  [Supported PDUs](#supported-pdus)). The host is a hostname or an IP address,
  and the port is the telnet CLI port of the PDU. powerbot ignores a `device`
  line with the wrong number of fields.
- `ipmi <path>`: the `ipmitool` binary to run. Without this line, powerbot
  looks for `ipmitool` on the path.
- `node <name> <pdu> <outlet> [<ip> <username> <password>]`: one physical
  machine. The first three fields map the node to an outlet on a `device`.
  Outlet names follow the convention of the PDU: Tripp Lite numbers them, and
  Server Tech uses names such as `.AA1`. The optional last three fields are the
  IPMI address and credentials of the node. For a node that has only IPMI, put
  `NA NA` in the PDU and outlet columns, as `ccc15` to `ccc19` do above.
- `loglevel <level>`: also send powerbot's log at that level to syslog.

powerbot stops with an error on a `node` line that does not have 4 or 7 fields,
keyword included. It also stops on an `ipmi` line that does not have exactly
one path and on a `loglevel` with an invalid level.

## IPMI

For nodes with IPMI columns, powerbot runs
`ipmitool -I lanplus -H <ip> -U <username> -P <password> <command>`. The
command is `chassis power on`, `chassis power off`, `chassis power cycle`, or
`chassis power status`. For `temp` and `info`, the commands are
`sdr type Temperature` and `sdr elist full`.

## Supported PDUs

- `tripplite`: Tripp Lite PDUs with the SNMPWEBCARD interface, driven through
  the telnet CLI, normally on port 5214. Written against a PDU3VSR10L2130.
  `status` is not implemented for this type and fails with an error.
- `servertech`: Server Tech switched CDUs, driven through the telnet CLI,
  normally on port 23. Outlets are named as the unit reports them, for
  example `.AA1` or `.AB5`.

powerbot has no daemon. It logs in to the PDU for every command and logs out
afterwards.

## Adding a PDU type

Implement the `PDU` interface from `cmd/powerbot/powerbot.go`:

```go
type PDU interface {
    On(map[string]string) error
    Off(map[string]string) error
    Cycle(map[string]string) error
    Status(map[string]string) error
}
```

`On`, `Off`, `Cycle`, and `Status` receive a map from node name to outlet name
(`ccc1` to `4` in the example above). Most implementations need only the
outlets, but the names help with logging.

Put the implementation in its own file, modeled on `tripplite.go` or
`servertech.go`. Then add a constructor with the signature
`func(host, port, username, password string) (PDU, error)` to the `PDUtypes`
map in `powerbot.go`. The map key becomes the `<type>` that you write in
`device` lines.

powerbot passes the `host` and `port` fields through untouched, so a driver for
a serial-attached unit can treat `host` as a device path. Such a driver can
ignore `port`, `username`, and `password`. Give them placeholder values in the
configuration.

## See also

- [Cluster setup](cluster.md)
- [Tools overview](../tools/index.md)
