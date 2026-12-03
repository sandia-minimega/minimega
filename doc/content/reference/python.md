# Python API

The Python bindings are generated from the same minimega command definitions as
the command API.

::: minimega
    options:
      members: [__version__, connect, Error, Response, print_rows, as_dict, discard]

## The connection

The connection's own methods. The methods generated from minimega's commands
are listed in the [command API](minimega.md).

::: minimega.minimega
    options:
      members: [errors_as_rows, namespace, check_version, flags, base_dir, files_dir, cc_filtered, streamResponses, vms, hosts, miniccc]

## Helper modules

::: minimega.responses

::: minimega.values

::: minimega.vms

::: minimega.hosts

::: minimega.cc

::: minimega.files

::: minimega.testing

::: minimega.util
