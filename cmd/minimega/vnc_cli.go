// Copyright (2014) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

var vncCLIHandlers = []minicli.Handler{
	{ // vnc
		HelpShort: "record VNC kb or fb",
		HelpLong: `
Record keyboard and mouse events sent via the web interface to the
selected VM. Can also record the framebuffer for the specified VM so that a
user can watch a video of interactions with the VM.

If record is selected, a file will be created containing a record of mouse
and keyboard actions by the user or of the framebuffer for the VM.

Note: recordings are written to the host where the VM is running. When the VM
is killed or flushed, its recordings stop.

An fb recording takes an option after the file name:

	maxsize=<size>  stop the recording as full when the file reaches this
	                size, in bytes, or with a K, M or G suffix

A full recording has a complete file. It stays in the "vnc" list, with FULL as
its time, until you stop it. For example, to record at most 1 GiB:

	vnc record fb vm-0 foo.fb maxsize=1G

The pause command pauses a recording, and the continue command continues it in
the same file:

	vnc pause fb vm-0
	vnc continue fb vm-0

The file does not contain the paused time. When a kb recording pauses or stops,
minimega writes release events for the keys and mouse buttons that are down.
When a kb recording continues, minimega writes a press event for each key that
is still down. When a VNC client disconnects, QEMU releases the keys that are
down, and minimega writes their release events.`,
		Patterns: []string{
			"vnc <record,> <kb,fb> <vm name> <filename> [option]...",
			"vnc <stop,> <kb,fb> <vm name>",
			"vnc <pause,> <kb,fb> <vm name>",
			"vnc <continue,> <kb,fb> <vm name>",
		},
		Call:    wrapVMTargetCLI(cliVNCRecord),
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
	},
	{
		HelpShort: "play VNC kb",
		HelpLong: `
Playback and interact with a previously recorded vnc kb session file.

If play is selected, the specified file (created using vnc record) will be read
and processed as a sequence of time-stamped mouse/keyboard events to send to
the specified VM(s). See "vm start" for a full description of the allowable
targets. VMs without a valid playback that are part of the target will return a
"kb playback not found" error.

Playbacks can be paused with the pause command, and resumed using continue. The
step command will immediately move to the next event contained in the playback
file. Use the getstep command to view the current vnc event. Calling stop will
end a playback.

VNC playback also supports injecting mouse/keyboard events in the format found
in the playback file. Injected commands must omit the time delta as they are
sent immediately:

	vnc inject vm-0 PointerEvent,0,465,245

New playback files can be injected as well:

	vnc inject vm-0 LoadFile,foo.kb

A relative path in an injected LoadFile is relative to the -filepath directory.

The type command types a string on the VM as key events. It types only
printable ASCII characters, Tab, and Enter, and it skips other characters.
minimega types the strings for one VM in order. While a playback runs on the
VM, the type command fails with an "already playing" error. A string can have
a maximum of 65,536 characters, and a maximum of 8 strings can wait for each
VM.

Comments in the playback file are logged at the info level. An example is given
below.

#: This is an example of a vnc playback comment`,
		Patterns: []string{
			"vnc <play,> <vm target> <filename>",
			"vnc <type,> <vm target> <str>...",
			"vnc <stop,> <vm target>",
			"vnc <pause,> <vm target>",
			"vnc <continue,> <vm target>",
			"vnc <step,> <vm target>",
			"vnc <getstep,> <vm target>",
			"vnc <inject,> <vm target> <cmd>",
		},
		Call:    wrapVMTargetCLI(cliVNCPlay),
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
	},
	{
		HelpShort: "reset VNC state",
		HelpLong: `
Resets the state for VNC recordings. See "help vnc" for more information.`,
		Patterns: []string{
			"clear vnc",
		},
		Call: wrapBroadcastCLI(func(ns *Namespace, _ *minicli.Command, _ *minicli.Response) error {
			ns.Recorder.Clear()
			ns.Player.Clear()
			return nil
		}),
	},
	{
		HelpShort: "list all running vnc playback/recording instances",
		HelpLong: `
List all running vnc playback/recording instances. See "help vnc" for more information.

The time of a recording is its recorded time, without pauses, or one of these:

	PAUSED  the recording is paused
	FULL    the file reached its maxsize
	ENDED   an fb recording ended by itself: its VNC connection ended, or
	        minimega could not read from the server or write the file

The file of a FULL or ENDED recording is complete, unless a write to it failed.
"vnc stop" then returns the error. The recording stays in the list until you
stop it.`,
		Patterns: []string{
			"vnc",
		},
		Call: wrapBroadcastCLI(cliVNCList),
	},
}

func cliVNCPlay(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	fname := c.StringArgs["filename"]
	// Ensure that relative paths are always relative to /files/
	if !filepath.IsAbs(fname) {
		// TODO: should we capture to the VM directory instead?
		fname = filepath.Join(*f_iomBase, fname)
	}

	target := c.StringArgs["vm"]

	// synchronize adding rows to resp.Tabular for getstep
	var mu sync.Mutex
	if c.BoolArgs["getstep"] {
		resp.Header = []string{"name", "step"}
	}

	return ns.Apply(target, func(vm VM, _ bool) (bool, error) {
		kvm, ok := vm.(*KvmVM)
		if !ok {
			return false, nil
		}

		id := kvm.GetName()
		rhost := fmt.Sprintf("%v:%v", kvm.GetHost(), kvm.VNCPort)

		switch {
		case c.BoolArgs["play"]:
			return true, ns.Player.Playback(id, rhost, fname)
		case c.BoolArgs["type"]:
			return true, ns.Player.Paste(id, rhost, strings.Join(c.ListArgs["str"], " "))
		case c.BoolArgs["stop"]:
			return true, ns.Player.Stop(id)
		case c.BoolArgs["inject"]:
			return true, ns.Player.Inject(id, rhost, c.StringArgs["cmd"])
		case c.BoolArgs["pause"]:
			return true, ns.Player.Pause(id)
		case c.BoolArgs["continue"]:
			return true, ns.Player.Continue(id)
		case c.BoolArgs["step"]:
			return true, ns.Player.Step(id)
		case c.BoolArgs["getstep"]:
			res, err := ns.Player.GetStep(id)
			if err != nil {
				return true, err
			}

			// append to tabular
			mu.Lock()
			defer mu.Unlock()

			resp.Tabular = append(resp.Tabular, []string{
				id,
				res,
			})

			return true, nil
		}

		// strange...
		return true, errors.New("unreachable")
	})
}

// parseRecordOptions returns the maxsize in the options of a recording of
// kind, or 0 for no limit.
func parseRecordOptions(kind string, opts []string) (int64, error) {
	var maxSize int64
	var set bool

	for _, opt := range opts {
		k, v, ok := strings.Cut(opt, "=")
		if !ok || k == "" {
			return 0, fmt.Errorf("invalid option %q: use key=value", opt)
		}

		switch {
		case k != "maxsize":
			return 0, fmt.Errorf("unknown option: %v", k)
		case kind != "fb":
			return 0, fmt.Errorf("option %v is not supported for %v recordings", k, kind)
		case set:
			return 0, fmt.Errorf("option %v is given more than once", k)
		case v == "":
			return 0, fmt.Errorf("option %v needs a value", k)
		}

		size, err := bridge.ParseSize(v)
		if err != nil {
			return 0, err
		}
		maxSize, set = size, true
	}

	return maxSize, nil
}

func cliVNCRecord(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	fname := c.StringArgs["filename"]
	// Ensure that relative paths are always relative to /files/
	if !filepath.IsAbs(fname) {
		// TODO: should we capture to the VM directory instead?
		fname = filepath.Join(*f_iomBase, fname)
	}

	vm, err := ns.FindKvmVM(c.StringArgs["vm"])
	if err != nil {
		return err
	}

	id := vm.Name
	rhost := fmt.Sprintf("%v:%v", vm.GetHost(), vm.VNCPort)

	if c.BoolArgs["record"] {
		if strings.HasPrefix(c.StringArgs["filename"], "maxsize=") {
			return errFilenameOption
		}

		kind := "fb"
		if c.BoolArgs["kb"] {
			kind = "kb"
		}
		maxSize, err := parseRecordOptions(kind, c.ListArgs["option"])
		if err != nil {
			return err
		}

		if kind == "kb" {
			return ns.RecordKB(id, rhost, fname)
		}
		return ns.RecordFB(id, rhost, fname, maxSize)
	}

	if c.BoolArgs["pause"] {
		if c.BoolArgs["kb"] {
			return ns.Recorder.PauseKB(id)
		}
		return ns.Recorder.PauseFB(id)
	}

	if c.BoolArgs["continue"] {
		if c.BoolArgs["kb"] {
			return ns.Recorder.ContinueKB(id)
		}
		return ns.Recorder.ContinueFB(id)
	}

	if c.BoolArgs["kb"] {
		return ns.Recorder.StopKB(vm.Name)
	}
	return ns.Recorder.StopFB(vm.Name)
}

// List all active recordings and playbacks
func cliVNCList(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	resp.Header = []string{"name", "type", "time", "filename"}

	resp.Tabular = append(resp.Tabular, ns.Recorder.Info()...)
	resp.Tabular = append(resp.Tabular, ns.Player.Info()...)

	return nil
}
