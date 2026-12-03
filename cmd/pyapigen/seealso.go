// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

// seeAlso maps a generated method to the hand-written helper that wraps it.
// The generated method returns the raw per-host responses of one command; the
// helper returns records or waits for a result. The text is appended to the
// method's docstring, so help(mm.vm_info) and editors point to the helper.
// Keep it in step with the helpers it names: the accessors (mm.vms,
// mm.hosts, mm.miniccc) in lib/minimega/vms.py, hosts.py and cc.py, and the
// connection's own methods in template.go.
var seeAlso = map[string]string{
	"args":         "for the flags as a dict, use mm.flags(); mm.base_dir() and mm.files_dir() give -base and -filepath.",
	"vm_info":      "for VM records merged across the namespace's hosts, use mm.vms.list(filters) or mm.vms.get(name).",
	"host":         "for Host records, use mm.hosts.list() or mm.hosts.get(name).",
	"mesh_status":  "for the number of hosts in the mesh, use mm.hosts.mesh_size().",
	"history":      "for each host's history as a list of lines, use mm.hosts.command_history().",
	"mesh_send":    "to run a shell, background or tap command on mesh hosts, this one included, use mm.hosts.mesh_run(hosts, command).",
	"ns_run":       "to kill processes by pattern on the namespace's hosts, use mm.hosts.kill(pattern).",
	"cc_clients":   "for Client records from every host, use mm.miniccc.clients().",
	"cc_commands":  "for Command records from every host, use mm.miniccc.commands().",
	"cc_exec":      "to run a command on one VM and wait for its exit code and output, use mm.miniccc.exec_wait(vm, cmd).",
	"cc_exec_once": "to run a command on one VM and wait for its exit code and output, use mm.miniccc.exec_wait(vm, cmd).",
	"cc_exitcode":  "to wait for a command's exit code, use mm.miniccc.wait_for_exitcode(cmd_id, client).",
	"cc_responses": "for each client's stdout, stderr and exit code, use mm.miniccc.read_responses(id).",
	"cc_send":      "to send a file to one VM and wait until it arrives, use mm.miniccc.send_wait(vm, src).",
	"cc_recv":      "to copy a file from one VM to a local path, use mm.miniccc.stream_recv(vm, src, dst).",
	"cc_mount":     "to copy files to or from a VM through a mount, use mm.miniccc.mount_send() or mm.miniccc.mount_recv().",
}
