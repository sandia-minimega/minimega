// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var externalProcesses = map[string]string{
	"mount":       "mount",
	"qemu-nbd":    "qemu-nbd",
	"qemu-img":    "qemu-img",
	"umount":      "umount",
	"dd":          "dd",
	"mkfs":        "mkfs.ext3",
	"extlinux":    "extlinux",
	"cp":          "cp",
	"sfdisk":      "sfdisk",
	"debootstrap": "debootstrap",
	"chroot":      "chroot",
	"bash":        "bash",
	"mksquashfs":  "mksquashfs",
	"genisoimage": "genisoimage",
}

// check for the presence of each of the external processes we may call,
// and error if any aren't in our path
func externalCheck() {
	for _, i := range externalProcesses {
		path, err := exec.LookPath(i)
		if err != nil {
			e := fmt.Sprintf("%v not found", i)
			log.Errorln(e)
		} else {
			log.Info("%v found at: %v", i, path)
		}
	}
}

// process returns the path of a program in externalProcesses.
func process(p string) (string, error) {
	return exec.LookPath(externalProcesses[p])
}

// waitDelay is how long vmbetter keeps reading the output of a program that
// exited, when a child process holds the output open. Tests replace it.
var waitDelay = 5 * time.Second

// job is one run of an external program.
type job struct {
	program  string // a key of externalProcesses
	args     []string
	stdin    string
	name     string    // name in the log, if not program
	out, err log.Level // log levels of stdout and stderr
}

// run runs the program and logs each line of its output. A signal to vmbetter
// stops the program and its children, and after that only umount can run.
func (j job) run() error {
	if err := ctx.Err(); err != nil && j.program != "umount" {
		return err
	}

	path, err := process(j.program)
	if err != nil {
		return err
	}

	name := cmp.Or(j.name, j.program)
	cmd := exec.Command(path, j.args...)
	if j.stdin != "" {
		cmd.Stdin = strings.NewReader(j.stdin)
	}
	stdout := newLogBuffer(j.out, name)
	defer stdout.end()
	stderr := newLogBuffer(j.err, name)
	defer stderr.end()
	var last tail
	cmd.Stdout, cmd.Stderr = stdout, io.MultiWriter(stderr, &last)
	cmd.WaitDelay = waitDelay
	isMount := j.program == "mount" || j.program == "umount"
	// own group for mount and umount: Ctrl-C signals the group of vmbetter
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: isMount}

	log.Debug("running: %v", cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	if !isMount {
		ended := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(ended)
			terminate(cmd.Process)
		})
		defer func() {
			if !stop() {
				<-ended
			}
		}()
	}
	err = cmd.Wait()
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		// ErrWaitDelay: the program exited, only a child process still runs
		return nil
	}
	if reason := last.lines(5); reason != "" && (j.err < log.ERROR || !log.WillLog(j.err)) {
		return fmt.Errorf("%v: %w: %v", name, err, reason)
	}

	// the reason, if any, is in the log
	return fmt.Errorf("%v: %w", name, err)
}

// terminate sends SIGTERM to p and its descendants: debootstrap has mounts to
// clean up. It finds the processes first, so the cleanup's get no signal.
func terminate(p *os.Process) {
	pids := descendants(strconv.Itoa(p.Pid))

	p.Signal(syscall.SIGTERM)
	for _, s := range pids {
		if pid, err := strconv.Atoi(s); err == nil {
			syscall.Kill(pid, syscall.SIGTERM)
		}
	}
}

// descendants returns the processes that pid started, directly or not. It
// leaves out mount and umount, which can belong to the cleanup of debootstrap.
func descendants(pid string) []string {
	children := map[string][]string{}
	paths, _ := filepath.Glob("/proc/[0-9]*/status") // only a bad pattern is an error
	for _, path := range paths {
		status, _ := os.ReadFile(path) // empty if the process exited
		name, _, _ := strings.Cut(string(status), "\n")
		if name == "Name:\tmount" || name == "Name:\tumount" {
			continue
		}
		_, parent, _ := strings.Cut(string(status), "\nPPid:\t")
		parent, _, _ = strings.Cut(parent, "\n")
		children[parent] = append(children[parent], filepath.Base(filepath.Dir(path)))
	}

	found := children[pid]
	for i := 0; i < len(found); i++ {
		found = append(found, children[found[i]]...)
	}

	return found
}

const tailSize = 1024

// tail keeps the last tailSize bytes written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	*t = (*t)[max(0, len(*t)-tailSize):]

	return len(p), nil
}

func (t tail) lines(n int) string {
	lines := strings.Split(strings.TrimSpace(string(t)), "\n")

	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// logBuffer passes the output of a program to the log. A write never waits
// for the log, so a log that nobody reads does not stall the program.
type logBuffer struct {
	mu     sync.Mutex
	change *sync.Cond // signals each change of the fields below
	buf    bytes.Buffer
	closed bool // no more output
	logged bool // the log has all lines
}

func newLogBuffer(level log.Level, name string) *logBuffer {
	b := &logBuffer{}
	b.change = sync.NewCond(&b.mu)
	log.LogAll(b, level, name)

	return b
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.change.Broadcast()

	return b.buf.Write(p)
}

// Read waits for output. LogAll calls it.
func (b *logBuffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for b.buf.Len() == 0 && !b.closed {
		b.change.Wait()
	}
	if b.buf.Len() == 0 {
		b.logged = true
		b.change.Broadcast()
	}

	return b.buf.Read(p) // io.EOF when it is empty
}

// end waits until the log has all lines. Do not write after it.
func (b *logBuffer) end() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.buf.WriteByte('\n') // so that LogAll logs a partial last line before end returns
	b.closed = true
	b.change.Broadcast()
	for !b.logged {
		b.change.Wait()
	}
}
