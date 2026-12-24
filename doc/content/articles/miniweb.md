---
description: Run miniweb, the web server for minimega, to view VMs and connect to their consoles, and set up passwords and TLS.
---

# miniweb


<a id="TOC_1."></a>

## Introduction

`miniweb` is a standalone webserver for minimega. It replaces the `web` API
that existed until the 2.3 release. We split `miniweb` out to improve
maintainability and ease feature development. As such, `miniweb` has many more
features than the old `web` API.

<a id="TOC_2."></a>

## Running miniweb

`miniweb` talks to minimega using the domain socket in minimega's `-base`
directory. For this reason, it must be run on a node that runs minimega,
preferably the head node. It has many flags, seen here:

```text
$ bin/miniweb -h
miniweb, Copyright (2017) Sandia Corporation.
Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
the U.S. Government retains certain rights in this software.
usage: miniweb [option]...
  -addr string
        listen address (default ":9001")
  -base string
        base path for minimega (default "/tmp/minimega")
  -bootstrap
        create password file for auth
  -cert string
        cert file for TLS in PEM format
  -console string
        path to minimega to enable console (e.g. bin/minimega)
  -key string
        key file for TLS in PEM format
  -level value
        set log level: [debug, info, warn, error, fatal] (default error)
  -logfile string
        specify file to log to
  -namespace string
        limit miniweb to a namespace
  -passwords string
        password file for auth
  -root string
        base path for web files (default "web")
  -v    log on stderr (default true)
  -verbose
        log on stderr (default true)
```

Some important flags are `-addr` which accepts a `host:port` tuple to listen
on, `-base` to match minimega's `-base` flag, and `-root` to specify the
location of the web files (`misc/web/` in the repo).

Logging is controlled with `-level`, `-logfile`, and `-verbose`.

The remaining flags will be described below.

<a id="TOC_3."></a>

## Authentication

`miniweb` supports per-path authentication so that users can be limited to
specific namespaces or VMs. The authentication is configured using the
`-bootstrap` and `-passwords` flags:

```text
$ bin/miniweb -bootstrap -passwords minimega.passwd
Configure /
Username: jon
Password:
Confirm Password:

Add additional users (Ctrl-D when finished):
Path: /vm/fritz
Username: fritz
Password:
Confirm Password:

Add additional users (Ctrl-D when finished):
Path: /vm/john
Username: john
Password:
Confirm Password:

Add additional users (Ctrl-D when finished):
Path:
```

This generates a password file with bcrypt hashed passwords:

```text
$ cat minimega.passwd
[
    {
        "path": "/",
        "username": "jon",
        "password": "JDJhJDEwJFZzSjNIRjFVbjc5Z2ZReUpxVmRZMS5WU2thaUNHS3RIczk5eExFMS5kdy5VUEQuY1pub1FT"
    },
    {
        "path": "/vm/fritz",
        "username": "fritz",
        "password": "JDJhJDEwJGc0VC93YkNtWVZjMWlteXF1dldrRy5zRkZWVm5GSzMxSjdNZFgwdGp6eklnZmtVaHVuUmhh"
    },
    {
        "path": "/vm/john",
        "username": "john",
        "password": "JDJhJDEwJGRLME5jVVM0bW1LNzBYOWQ2YmNPZ09LLk92NlVPZEJTdTdUT0tYSm84RzA1akZjRWxsbGwu"
    }
]
```

To run `miniweb` with this password file, simply drop the `-bootstrap` flag:

```text
$ bin/miniweb -passwords minimega.passwd
```

Access to a resource is recursive -- if there are rules for jon with `/` and
fritz with `/vm/fritz`, then both jon and fritz can access `/vm/fritz`. To
limit access to a namespace, `foo`, the path should be `/foo/`.

Without the `-namespace` flag, a rule for a namespace covers both forms of its
URLs, for example `/foo/vms` and `/vms?namespace=foo`. If a rule covers the path
with the namespace, `miniweb` ignores the rules that cover only the path without
the namespace, such as `/vm/fritz`, for that URL. With the `-namespace` flag, the
rules have no namespace. Use a path such as `/vms`.

The console, the files, and the list of the namespaces are the same in each
namespace. If a rule covers `/files`, for example the rule for `/`, only a user who
can open both `/files` and `/foo/` can open `/foo/files`. The same is true for
`/console`, `/command`, `/commands`, and `/namespaces`. To give a user of `/foo/`
access to the files, add a rule with the path `/files/` for this user.

Always add a rule for `/`. Without the `-namespace` flag, a URL with no namespace,
such as `/vms`, uses the active namespace of minimega, and a rule for `/foo/` does
not cover it.

The password file format is intentionally simple so that external scripts can
generate it when there are dozens or hundreds of individual path rules.

`miniweb` also supports TLS to protect the usernames and passwords. It accepts
a PEM encoded key and certificate. To generate a key and self-signed
certificate, you can use:

```text
$ openssl req -x509 -newkey rsa:4096 -keyout key.pem -out cert.pem -days 365
```

And then start `miniweb` with:

```text
$ bin/miniweb -key key.pem -cert cert.pem
```

TLS also removes the "Running without HTTPS is not recommended" warning. The
noVNC console shows this warning when the browser does not treat the page as
secure.

<a id="TOC_4."></a>

## Namespaces

`miniweb` interacts with namespaces in two ways: the `-namespace` flag and via
URL paths.

When `-namespace` is set, `miniweb` only interacts with the specified
namespace. This disables the URL path-based method.

The URL path-method allows you to prefix URLs with the desired namespace, for
example, `/foo/vms` shows the VMs page for the `foo` namespace. `/vms` shows
VMs for whatever namespace the head node is currently in. The `/namespaces`
page displays a list of the available namespaces with links to the VMs and VLAN
pages.

<a id="TOC_4.1."></a>

### VLANs

`/vlans` shows the active VLAN aliases. It may be prefixed with a namespace to
see aliases for that namespace.

<a id="TOC_4.2."></a>

### Files

`/files/` shows a directory listing for hosts in the active namespace. It may
be prefixed with a namespace to see listings for hosts in that namespace.
Additional subdirectories can be appended to the path such as `/files/foo/`.

In a later version, `miniweb` will support uploading and downloading files
through this interface.

<a id="TOC_5."></a>

## VMs

The `/vms` page shows VMs in the active namespace and can be prefixed with a
namespace. There are two views -- the view from the `vm info` API and the view
from the `vm top` API. In the VM info table, there are buttons to update the
state of VMs. You may start, pause, or kill VMs through this interface. Once a
VM is killed, it is no longer shown in the list but can be restarted via the
CLI.

<a id="TOC_5.1."></a>

### Connecting to VMs

`miniweb` supports VNC for KVM VMs, `xterm.js` for containers, and a
gRPC-based display console for Android VMs. These are all accessed via the
`/vm/<name>/connect/` path.

For Android VMs, the console streams live PNG frames from the emulator over
a WebSocket and supports mouse, keyboard, scroll, hardware button, GPS,
and orientation controls. See the [Android VM guide](android.md) for details.

The container's web console allows multiple users to view the same console at
the same time. minimega stores some "scrollback" from the container's console,
so when a new console connects it can re-play recent output rather than present
a blank screen.

Note that miniweb assumes that it can directly connect to the VM using the host
and port from `vm info`. This can cause issues if your machine has a firewall
that blocks external connections. If you see errors in miniweb's log that it
cannot connect, you may need to modify your firewall rules to allow the
connections.

<a id="TOC_5.2."></a>

### Screenshots

Each KVM and Android VM can return its current screenshot to `miniweb` via the
`/vm/<name>/screenshot.png` path. KVM screenshots use the minimega CLI, while
Android screenshots are fetched directly from the emulator via gRPC.

<a id="TOC_6."></a>

## Console

`miniweb` includes a minimega console via `/console`. It is disabled by default
but can be enabled with the `-console` flag:

```text
$ miniweb -console bin/minimega
```
