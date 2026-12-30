---
description: Generate HTTP, HTTPS, SSH, SMTP, IRC, FTP, FTPS, and DNS traffic with protonuke, which runs as a client or as a server.
---

# protonuke

protonuke is a simple, standalone, configuration-less traffic generator for IP
networks. One binary acts as a client for HTTP, HTTPS, SSH, SMTP, IRC, FTP,
FTPS, and DNS, and with `-serve`, as a server for the same protocols. Use it to
fill an experiment with plausible background traffic without installing web
servers or mail systems in your guests.

The packages install protonuke as `/opt/minimega/bin/protonuke` with a symlink
at `/usr/bin/protonuke`, and the Docker image has it in `/opt/minimega/bin`. A
source build produces `bin/protonuke` and, for Windows, `bin/protonuke.exe`.
protonuke usually runs inside guests, so add it to a [vmbetter](vmbetter.md)
image, or push the binary into VMs and start it with the [cc](cc.md) API.

## How it works

Every flag that names a protocol enables that service. Without `-serve`,
protonuke is a client, and the remaining arguments are its targets. With
`-serve`, protonuke starts a server for each enabled protocol, and the targets
are optional. protonuke servers work with any client, and protonuke clients work
with any server that speaks the protocol.

Targets are hostnames, IP addresses, or CIDR subnets, combined with commas:

```bash
protonuke -http 10.0.0.0/24,mail.example.com,2001:db8::10
```

A subnet expands to every address in it except the network and broadcast
addresses, so a `/24` contributes 254 targets. The largest subnet is a `/8` for
IPv4 and a `/104` for IPv6. Each enabled client protocol runs
its own loop. Before every action, the loop sleeps for a random interval, drawn
from a normal distribution with mean `-u` and standard deviation `-s` and
clamped to `[-min, -max]`. Then the loop picks one target at random from the
expanded list and performs one action, such as an HTTP page load, one email, or
one DNS query.

protonuke does not contact all targets at once, so a large subnet spreads the
same rate of actions across more addresses. To go faster, lower `-u`. With
`-u 0`, each loop acts as fast as the network allows.

At every `-report` interval (10 seconds by default), protonuke prints a table of
totals and per-minute rates for each enabled protocol. `-level info` also logs
every transaction with its duration.

TLS-enabled servers (HTTPS, FTPS, SMTP) use a self-signed certificate that
protonuke generates at startup and that is valid for a year. If you supply both
`-httptlscert` and `-httptlskey`, the servers use your certificate instead.
Clients do not verify server certificates.

## Flags

General:

| Flag | Default | Purpose |
|---|---|---|
| `-serve` | `false` | Run servers for the enabled protocols instead of clients. |
| `-u` | `1s` | Mean time between actions, per protocol. |
| `-s` | `0` | Standard deviation of the time between actions. |
| `-min` | `0` | Shortest allowed interval. |
| `-max` | `1m` | Longest allowed interval. |
| `-report` | `10s` | Time between statistics reports. `0` disables them. |
| `-ipv4` | `true` | Use IPv4. |
| `-ipv6` | `true` | Use IPv6. Disable one of the two to force the other. At least one must stay enabled. DNS, IRC, FTP, and FTPS ignore both flags. |
| `-tlsversion` | | Highest TLS version the HTTPS and FTPS clients will negotiate: `tls1.0`, `tls1.1`, `tls1.2`, or `tls1.3`. |
| `-level`, `-logfile`, `-v` | `error`, none, `true` | Logging. |

HTTP and HTTPS:

| Flag | Default | Purpose |
|---|---|---|
| `-http` | `false` | Enable HTTP (port 80). |
| `-https` | `false` | Enable HTTPS (port 443). |
| `-httproot <dir>` | | Server: serve this directory instead of the generated page. |
| `-httpimagesize <size>` | `3MB` | Server: size of the generated `image.png`. Accepts a `B`, `KB`, or `MB` suffix. A bare number means megabytes. |
| `-httpgzip` | `false` | Server: gzip the generated image. |
| `-httpcookies` | `false` | Client: keep a cookie jar across requests. |
| `-http-user-agent <string>` | | Client: send this `User-Agent` header. |
| `-httptlscert <file>`, `-httptlskey <file>` | | Server: PEM certificate and key for HTTPS, also used by the FTPS and SMTP servers. |

SSH:

| Flag | Default | Purpose |
|---|---|---|
| `-ssh` | `false` | Enable SSH (port 22). |

SMTP:

| Flag | Default | Purpose |
|---|---|---|
| `-smtp` | `false` | Enable SMTP (port 25). |
| `-smtptls` | `true` | Client: attempt `STARTTLS` on each connection. If it fails, fall back to plaintext. |
| `-smtpmail <file>` | | Client: JSON file of messages to send instead of the built-in corpus. |
| `-smtpuser <user>` | | Client: recipient, at the target host, for messages with an empty `To`. |

IRC:

| Flag | Default | Purpose |
|---|---|---|
| `-irc` | `false` | Enable IRC. |
| `-ircport <port>` | `6667` | Port for the IRC client and server. |
| `-channels <list>` | `#general,#random` | Comma-separated channels the client can join. |
| `-messages <file>` | | Client: text file, one message per line, used instead of the built-in lorem ipsum lines. |
| `-markov` | `true` | Client: generate chat with a Markov chain trained on the messages. `-markov=false` sends the lines verbatim. |

FTP and FTPS:

| Flag | Default | Purpose |
|---|---|---|
| `-ftp` | `false` | Enable FTP (port 21). |
| `-ftps` | `false` | Enable explicit FTPS (`AUTH TLS` on port 21). |
| `-ftpfilesize <size>` | `500KB` | Server: size of the generated file that clients download. Same suffixes as `-httpimagesize`. |

DNS:

| Flag | Default | Purpose |
|---|---|---|
| `-dns` | `false` | Enable DNS (UDP port 53). |
| `-dnsv4` | `false` | Enable DNS. The client asks only for `A` records. |
| `-dnsv6` | `false` | Enable DNS. The client asks only for `AAAA` records. |
| `-random-hosts` | `false` | Server: answer an `A` or `AAAA` query with a random address when no target was given, or when the picked target is not an address of that family. |

## Protocols

### HTTP and HTTPS

The client requests `http://<target>/` (or `https://`), reads the body, and
fetches every `src=` reference that it finds (images, scripts, style sheets). It
adds every `href=` link to a cache of up to 128 URLs. The next request picks a
random entry from that cache, so the client moves through a site instead of
reloading its front page. Links, `src=` references, and redirects can take the
client to hosts that are not targets. Connections use a 30-second dial timeout.

The client report counts complete page loads, without the `src=` files. The
server report counts every request.

The server listens on port 80 and 443. Without `-httproot`, every `GET` returns
a generated page with a heading, the request URI, three random links back to the
same host, a hit counter, and `<img src=image.png>`. `image.png` is random noise
of `-httpimagesize` bytes, and a client can ask for another size with
`image.png?size=1MB`.

A `POST` gets `202 Accepted`, and responses carry a
`Server: protonuke/<revision>` header. The server disables keep-alive, so each
request is a new connection. With `-httproot`, the server serves the directory
as is.

![The generated protonuke page in a browser](protonuke.png){ data-title="The generated protonuke page in a browser" }

### SSH

The client connects to `<target>:22` as user `protonuke` with password
`password` and opens a shell. On a tick with no session, it opens one.
Otherwise, it does one of these actions:

- With 10% probability, it opens another session.
- With 10% probability, it closes a random session.
- The rest of the time, it types a random base64 string of up to 172 characters
  into a random session and waits for the echo, like a user at a prompt.

The report counts bytes typed.

The server listens on port 22 with a fixed host key and accepts only
`protonuke`/`password`. It presents a `> ` prompt that echoes each line back,
and it does not run commands.

### SMTP

The client connects to `<target>:25`, picks a random message, and sends it.
Messages come from a built-in corpus or from a `-smtpmail` JSON file:

```json
[
    {
        "To": "accounting@mail.com",
        "From": "helpdesk@mail.com",
        "Subject": "Scheduled maintenance",
        "Msg": "benign message"
    },
    {
        "To": "victim@mail.com",
        "From": "evil@example.com",
        "Subject": "Invoice attached",
        "Msg": "CONFIDENTIAL",
        "File": "invoice.pdf"
    }
]
```

An empty `To` becomes the `-smtpuser` user, or else a random user, at the target
host. An IP address target is written as `user@[10.0.0.1]` or
`user@[IPv6:2001:db8::10]`. An empty `From`
becomes a random user at `protonuke.org`. `File` names a file to attach,
base64-encoded in a MIME part. If `File` is a directory, protonuke chooses a
random file inside it for each message. With `-smtptls` (the default), the
client tries `STARTTLS`. If the server declines, the client continues in
plaintext, with a warning.

The client report counts the messages that the server accepted, and the server
report counts the messages that it received completely.

The server listens on port 25 and greets with
`220 protonuke: Less for outcasts, more for weirdos.`. It offers `STARTTLS` and
accepts mail without relaying it. Its status codes follow the RFC, but the text
after them is protonuke's own, which makes the server easy to tell from a real
mail server.

### IRC

The client connects to one random target on `-ircport` and picks a nickname from
a built-in list, with a random number appended on collision. It joins a random
subset of `-channels` and greets each channel with `yo`.

If `-markov` has its default value and another protonuke client in the channel
answers, the two clients pair up and take turns talking, one message per tick.
The text comes from a Markov chain trained on the built-in lorem ipsum lines or
on the lines of `-messages`.

With `-markov=false`, there is no conversation. Every tick, the client sends one
of those lines, unchanged, to a random channel that it joined. A private message
that mentions the nickname gets a greeting back.

The client report counts the lines that it sends, and the server report counts
the lines from its clients.

The server is a plain IRC daemon on `-ircport` that relays traffic between
clients and serves no content of its own.

### FTP and FTPS

The client connects to `<target>:21` and logs in as `anonymous` with password
`anonymous` in plaintext. With `-ftps`, the client honors `-tlsversion`, but it
issues `AUTH TLS` only after that login, so the credentials are never protected.

The client then performs one random action per tick: `PWD`, `SYST`, `SIZE` and
`LIST`, a `RETR` of `/tmp/ftpimage` whose content the client discards, or
`QUIT`. After `QUIT`, the next tick reconnects.

The report counts commands. With both `-ftp` and `-ftps`, the server counts all
of them in the `ftps` row.

The server listens on port 21 and accepts any credentials. Every path that a
client asks for resolves to one generated PNG of `-ftpfilesize` bytes, and the
server accepts uploads and drops them. Passive-mode transfers advertise the last
non-loopback IPv4 address that the host enumerates. `-ftps` enables explicit
FTPS with the generated or supplied certificate.

### DNS

The client sends one UDP query per tick to `<target>:53` for a random domain
from a built-in list. It chooses the record type at random from `A`, `AAAA`,
`CNAME`, `MX`, `NS`, and `SOA`. With `-dnsv4`, the type is always `A`, and with
`-dnsv6`, always `AAAA`.

The report counts the queries that got a reply.

The server answers authoritatively on UDP port 53 with a TTL of 59 seconds. It
answers an `A` or `AAAA` query with one random entry from the target list, so
`protonuke -serve -dns 10.0.0.0/24` returns addresses in that subnet.

The server does not retry the pick. If the chosen entry is not an address of the
right family, the answer is `NXDOMAIN`, or a random address when `-random-hosts`
is set. A mixed IPv4 and IPv6 target list therefore produces intermittent
`NXDOMAIN` replies.

`CNAME`, `MX`, and `SOA` queries get synthesized records (`cname.<name>`,
`mx.<name>`, `ns.<name>`). Other types get an empty answer.

## Examples

Serve every protocol with debug logging:

```bash
protonuke -serve -http -https -ssh -smtp -irc -ftp -dns -level debug
```

Serve HTTP and HTTPS with your own content, here a single large image behind a
minimal `index.html`:

```bash
mkdir www
dd if=/dev/urandom of=www/bigfile.png count=1024 bs=1M
echo "<img src=bigfile.png>" > www/index.html
protonuke -serve -http -https -httproot www
```

Generate traffic on every protocol toward one host:

```bash
protonuke -http -https -smtp -ssh -irc -ftp -dns server.example.com
```

Load a subnet plus one named host over HTTP as fast as possible:

```bash
protonuke -u 0 -http 10.0.0.0/24,www.example.com
```

Send a curated set of emails, with attachments drawn from a directory, once
every thirty seconds on average:

```bash
protonuke -smtp -smtpmail mail.json -u 30s -s 10s mail.example.com
```

## See also

- [Command and Control (cc)](cc.md) for pushing protonuke into VMs and starting it
- [Building images with vmbetter](vmbetter.md)
- [Network capture](capture.md) for recording the traffic
- [Tools overview](../tools/index.md)
