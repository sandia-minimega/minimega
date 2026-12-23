---
description: Generate HTTP, HTTPS, SSH, SMTP, and IRC traffic with protonuke, which runs as a client or as a server.
---

# protonuke

> simple traffic generation

<a id="TOC_1."></a>

## Introduction

protonuke is a simple, standalone, configuration-less traffic generator for IP
networks.

protonuke runs on Windows, Linux, MacOS operating systems, and x86-64 and ARM
architectures. It supports HTTP, HTTPS, SSH, and SMTP protocols. For TLS
enabled protocols (HTTPS and optionally SMTP), certificates are self-signed and
generated at startup.

protonuke also has servers for each of the protocols provided, and so can act
as either server or client. protonuke servers do not require protonuke clients,
and protonuke clients do not require protonuke servers. Each server/client has
either a built-in corpus of data (for example, the SMTP client has a
multi-lingual corpus of email), or generates content at runtime (the HTTP/S
servers generate content, including images, at each pageload.) Most services
can serve user content instead of the built-in services.

All server/client modes are set with command line switches, and require no
configuration.

<a id="TOC_2."></a>

## Client modes

To use protonuke as a client, you must, at minimum, enable one or more services
and provide at least one server to connect to. For example, to set protonuke to
issue HTTP and HTTPS requests to google.com:

```shell
protonuke -http -https google.com
```

Using default arguments otherwise, protonuke will connect over HTTP and HTTPS
to google.com, issue transactions at a random rate, and periodically report on
transaction statistics.

<a id="TOC_2.1."></a>

### Specifying hosts

For any of the client services, the final argument of the protonuke command
line is the hosts protonuke should connect to. You can specify host names, IP
addresses, or CIDR-notation subnets. You can stack any of these by listing
hosts, seperated by commas. For example:

```shell
protonuke -http google.com,10.0.0.0/24,facebook.com
```

At runtime, protonuke will pick a random host within the list of provided hosts
to issue a transaction on.

<a id="TOC_2.2."></a>

### Client protocols

Client protocols can be stacked to enable multiple protocols on a single
protonuke instance. For example, to use SSH and SMTP:

```shell
protonuke -ssh -smtp google.com
```

<a id="TOC_2.2.1."></a>

#### HTTP and HTTPS

The HTTP and HTTPS protocols are enabled with the `-http` and `-https` flags.
At runtime, protonuke will pick a host at random from the supplied list of
hosts to connect to by issuing a simple HTTP GET. Returned HTML is parsed for
CSS, javascript, and images, and those are downloaded from the server within
that transaction. URLS from the returned HTML is added to the possible list of
transactions to issue next, along with the list of provided hosts.

<a id="TOC_2.2.2."></a>

#### SSH

The SSH protocol will create a persistent connection to a host provided in the
host list, picked at random just as the HTTP and HTTPS protocols. Enable the
SSH protocol with `-ssh`. Active connections will periodically issue small
chunks of data, similar to a user typing on a command line. Occasionally,
connections are also dropped.

<a id="TOC_2.2.3."></a>

#### SMTP

The SMTP protocol attempts to send pre-specified email from either the built-in
corpus, or from a user provided JSON file containing email. By default, the
SMTP protocol will attempt to use TLS on new connections, and fall back to
plaintext if the server does not support TLS. To disable TLS, use
`-smtptls=false`.

By default, the username is randomized for each sent email. To override this
with the built-in corpus, use `-smtpuser=<username>` to set a single username.

The user can provide a JSON formatted corpus of email to use instead of the
built-in corpus. Specify user-provided email with `-smtpmail=<file>`. For
example:

```text
[
    {
        "To":"foo@mail.com",
        "From":"bar@mail.com",
        "Msg":"benign message"
    },
    {
        "To":"victim@mail.com",
        "From":"evil@example.com",
        "Msg":"CONFIDENTIAL",
        "File": "foo"
    }
]
```

The optional `File` field in the above JSON example allows you to specify a
specific file, or directory of files to be used when sending that email. If a
specific file is given, that file will be MIME encoded as part of the email. If
a directory is given, then a random file from that directory will be chosen and
sent. If no file or directory is given, no file will be sent.

<a id="TOC_2.2.4."></a>

#### IRC

The clients will attempt to communicate with one another using Markov chains. By default,
the clients will join rooms `#general` and `#random`, and their markov chains are fed with
the 'lorem ipsump' text. Both of these parameters can be modified with user input.

<a id="TOC_2.3."></a>

### Additional client configuration options

There are a number of additional client configuration options that impact all
enabled protocols:

- `-ipv4` Enable/disable IPv4 support. Enabled by default.
- `-ipv6` Enable/disable IPv6 support. Enabled by default.
- `-min`, `-max`, `-s`, `-u` Normal distribution parameters (minimum/maximum time, standard deviation, and mean) for timing between events.
- `-report` Time between reporting event statistics.

<a id="TOC_3."></a>

## Server modes

Server modes are enabled in a way similar to the client modes (`-http`,
`-https`, etc.), and is enabled by specifying the `-serve` flag. Enabling
`-serve` will enable the server for all specified protocols. By default, the
server modes use built-in content generators for each protocol.

<a id="TOC_3.1."></a>

### HTTP and HTTPS

The HTTP and HTTPS servers generate content for each incoming transaction from
an internal content generator. Generated content includes generated URLs and
images, as shown below.

![protonuke.png](protonuke.png)

User provided content can be served instead of the built-in webserver by
specifying a directory with the `-httproot` flag.

The user can adjust the size of the image served in the built-in webserver by
using the `-httpimagesize` flag. This argument takes a number in megabytes.

The user can also specify a TLS certificate and key, instead of having
protonuke generate a cert at launch time, by using the `-httptlscert` and
`-httptlskey` flags.

<a id="TOC_3.2."></a>

### SSH and SMTP

Both SSH and SMTP servers simply receive traffic from clients, and do not
serve any specific content. SMTP servers will not relay mail. The SMTP
server's status codes are RFC-compliant, but the accompanying descriptive
text is unique to protonuke; this makes it easier to determine if you
are connected to a protonuke SMTP server or some other server software.

<a id="TOC_3.3."></a>

### IRC

IRC servers simply forward client traffic where relevant and do not
serve any specific content. The default IRC port is 6667 but can be modified by user input.

<a id="TOC_4."></a>

## Examples

Serve all protocols with default arguments and debug logging:

```shell
protonuke -http -https -ssh -smtp -irc -serve -level debug
```

Serve HTTP and HTTPS with custom content - a large file in a simple index.html:

```shell
mkdir www
dd if=/dev/random of=www/bigfile.png count=1024 bs=1M
echo "<img src=bigfile.png>" > www/index.html
protonuke -httproot www -http -https -serve
```

Start a client on all protocols, connecting to google.com:

```shell
protonuke -http -https -smtp -ssh -irc google.com
```

Start a client on HTTP, connecting to hosts in a subnet, as well as google.com,
and go as fast as possible by setting parameters on the normal distribution:

```shell
protonuke -u 0 -http 10.0.0.0/24,google.com
```
