# Logging

<a id="TOC_1."></a>

## Introduction

minimega and its helper programs use the `minilog` package for logs. This
article explains the log levels, the log files, the JSON format, the
OpenTelemetry format, and how developers add fields to a log line.

<a id="TOC_2."></a>

## Levels and flags

The levels are `debug`, `info`, `warn`, `error` and `fatal`. The default level
is `error`. A level includes all levels above it.

| Flag | Meaning |
| --- | --- |
| `-level` | Base level for all log destinations. |
| `-logfile` | Write text lines to a file. |
| `-logjson` | Write one JSON object per line to a file. |
| `-logotlp` | Write one OTLP/JSON object per line to a file. |
| `-logdedup` | Window for repeat suppression. Off by default (`0`). Use a value such as `5s` to turn it on. |
| `-logcomponent` | Component levels, for example `ron=debug,bridge=warn`. |

<a id="TOC_3."></a>

## Commands

| Command | Meaning |
| --- | --- |
| `log level <level>` | Set the base level. |
| `log level <level> <component>` | Set the level of one component. |
| `log component` | List the component levels and the components seen so far. |
| `clear log component [name]` | Remove one component level, or all of them. |
| `log json [file]` | Print or set the JSON file. |
| `log otlp [file]` | Print or set the OTLP/JSON file. |
| `clear log json`, `clear log otlp` | Stop the file. |
| `log dedup [window]` | Print or set the repeat window. Use `off` or `0` to turn it off. |
| `clear log dedup` | Go back to the `-logdedup` value. |

`clear log level` also removes all component levels. `clear log` resets
everything.

A component is the Go package of the code that logs, for example `ron`,
`bridge` or `iomeshage`. For the `minimega` command, it is the source file
without `.go`, for example `kvm` or `vms`. A component name for a level need
not equal the `component` key in the JSON file. The key holds the name that
the code sets, if any.

The mesh log destination never goes below `info`, also for a component level.
Mesh debug lines would loop back into the mesh.

<a id="TOC_4."></a>

## Text lines

The text format is the same as in earlier versions. A line looks like this:

```text
2026/12/05 07:20:40 INFO kvm.go:123: launching vm=vm0 ns=default
```

The third word is the level. The mesh log destination reads it, so it must
not change. Fields from the developer API come after the message as `key=value`
pairs. A value with a space, `=` or a quote is quoted.

<a id="TOC_5."></a>

## JSON lines

One JSON object is one line. These keys are fixed. Other tools read them.

| Key | Meaning |
| --- | --- |
| `time` | Time in RFC3339 with nanoseconds. |
| `level` | One of `DEBUG`, `INFO`, `WARN`, `ERROR`, `FATAL`. |
| `msg` | The message. |
| `src` | `dir/file.go:123`, the last two path elements. A string. Not set for lines from `LogAll`. |
| `component` | Only when the code sets it. It wins over the file name in `src`. |
| `node` | Only on lines that came over the mesh. It is the origin node. |
| `vm`, `ns` | Fields from `log.With`. |

Other keys can appear, for example `repeated` on a summary line and
`origin_level` on a forwarded line. A field with a reserved key (`time`,
`level`, `msg`, `src`, `node`) gets the prefix `attr.`.

A line from another node keeps its own time and its `file.go:123` source.
Here `src` holds the file name only, with no directory, because the text line
has no directory. A local line has `dir/file.go:123`. The time in a text line has no zone, so the receiver
reads it in its own zone. Set the same zone on all nodes. A `FATAL` line from
another node is logged as `ERROR` here, with `origin_level` set to `FATAL`.
`vm` and `ns` do not cross the mesh. They stay in the JSON file of the origin
node.

The files open with `O_APPEND`. minimega does not rotate them. Use
`copytruncate`, or rename the file and run `log json <same path>` to reopen it.
The file mode is `0660`, cut by `umask`, like `-logfile`.

<a id="TOC_6."></a>

## Repeat suppression

This is off by default. Turn it on with `-logdedup 5s` or `log dedup 5s`.
When it is on, equal `INFO`, `WARN` and `ERROR` lines in one window print
once. The text log then has fewer lines and a summary line, so check any tool
that reads it. The lines must
have the same call site, message and fields. At the end of the window, one line
shows the count:

```text
launch failed (repeated 41 more times in 5s)
```

`DEBUG` lines, `FATAL` lines, lines from `LogAll` and lines from other nodes
are never collapsed. Pending summaries print on `Fatal`, on `log.Flush()` and
when you turn the window off. The summary of a repeat is lost if the
process dies inside the window, for example on a panic. Use `-logdedup 0` to see every line.

<a id="TOC_7."></a>

## OpenTelemetry

The `-logotlp` file follows the OpenTelemetry Logs Data Model without the
OpenTelemetry SDK. Each line is one OTLP/JSON `ExportLogsServiceRequest` with
one log record. The OpenTelemetry Collector `otlpjsonfile` receiver reads it
without parsing rules. The flat JSON file does not change. It has no
OpenTelemetry keys.

The program does not send logs over the network. To get logs to a backend, run a
Collector that reads the file. The `otlpjsonfile` and `filelog` receivers are
in the `otelcol-contrib` build, not in the core build.

Severity numbers are the lowest number of each OpenTelemetry range.

| Level | `severityText` | `severityNumber` |
| --- | --- | --- |
| debug | `DEBUG` | 5 |
| info | `INFO` | 9 |
| warn | `WARN` | 13 |
| error | `ERROR` | 17 |
| fatal | `FATAL` | 21 |

Mapping of a record:

| OpenTelemetry | Source |
| --- | --- |
| `timeUnixNano` | Record time, as a decimal string. |
| `observedTimeUnixNano` | Not set. The Collector sets it. |
| `severityText`, `severityNumber` | The level, see above. |
| `body` | The message. |
| attribute `code.file.path` | The source file path from the Go runtime (absolute, or module relative with `-trimpath`). A forwarded line has the file name only. |
| attribute `code.line.number` | The source line. |
| attribute `minimega.component` | The `component` of the code, when set. |
| attribute `minimega.vm.name` | The `vm` field. |
| attribute `minimega.namespace` | The `ns` field. |
| attribute `minimega.node` | The origin node of a forwarded line. |
| attribute `minimega.log.repeated` | The count on a repeat summary line. |
| attribute `minimega.origin_level` | `FATAL` on a forwarded line that was a fatal. |
| attribute `minimega.<key>` | Other fields. |
| resource `service.name` | `minimega` for all programs. |
| resource `service.version` | The minimega version. `minimega`, `miniccc` and `minirouter` set it at start. |
| resource `service.instance.id` | A random UUID, made once for each process. It does not change when the file is reopened. |
| resource `host.name` | The host name of the node that writes the file. |
| resource `process.executable.name` | The name of the program. |
| `traceId`, `spanId`, `flags` | Not set. They are reserved for a later version. |

`minimega.node` is an attribute and not `host.name`, because a forwarded line
was written by another node.

Example A reads the OTLP file. It needs no parsing:

```yaml
receivers:
  otlpjsonfile:
    include: [/var/log/minimega/otlp.jsonl]
exporters:
  debug: {verbosity: detailed}   # or otlphttp to your backend
service:
  pipelines:
    logs: {receivers: [otlpjsonfile], exporters: [debug]}
```

Example B reads the flat JSON file with the `filelog` receiver. It needs no
change in minimega. We did not test it in CI.

```yaml
receivers:
  filelog:
    include: [/var/log/minimega/minimega.json]
    operators:
      - type: json_parser
        timestamp:
          parse_from: attributes.time
          layout_type: gotime
          layout: 2006-01-02T15:04:05.999999999Z07:00
        severity:
          parse_from: attributes.level
```

<a id="TOC_8."></a>

## For developers

Log calls such as `log.Info("...")` stay as they are. To add fields to all
lines of a scope, use `log.With`:

```go
l := log.With("vm", vm.Name, "ns", vm.Namespace)
l.Info("launching")
l.With("uuid", u).Warn("no heartbeat for %v", d)
log.With("component", "ron").Debug("...")
```

`With` takes key and value pairs, or `slog.Attr` values. The key `namespace`
becomes `ns`. A wrong argument list never panics. The `Logger` has the same
ten methods as the package.

Use these rules for levels:

1. Use `debug` for routine events that happen once for each VM, bridge or
   connection, and for events in a loop.
2. Use `warn` when an operator must act or when something is degraded.
3. If an error is returned, log it once, where the code handles it.
4. Use `fatal` only at startup and in a process that must exit.
5. Write the message in lower case, and put ids in fields.

Call `log.WillLog(log.DEBUG)` before you build a costly message.

A log destination may log from inside its `Write`. It must filter its own
lines (see `log filter`), as the mesh destination does. If it does not, the
call waits for the lock of its own writer.
