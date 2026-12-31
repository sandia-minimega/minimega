// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build windows
// +build windows

// adapted from https://github.com/tarm/goserial/blob/master/serial_windows.go

package main

import (
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type virtioPort struct {
	f  *os.File
	fd syscall.Handle
	rl sync.Mutex
	wl sync.Mutex
	ro *syscall.Overlapped
	wo *syscall.Overlapped

	// deadline of a write, protected by wl
	deadline time.Time
}

// setWriter sets a write deadline on such a connection
var _ deadlineConn = (*virtioPort)(nil)

func dialSerial(path string) (io.ReadWriteCloser, error) {
	log.Debug("ron dialSerial: %v", path)

	h, err := syscall.CreateFile(syscall.StringToUTF16Ptr(path),
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		0,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL|syscall.FILE_FLAG_OVERLAPPED,
		0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)

	ro, err := newOverlapped()
	if err != nil {
		return nil, err
	}

	wo, err := newOverlapped()
	if err != nil {
		return nil, err
	}

	conn := new(virtioPort)
	conn.f = f
	conn.fd = h
	conn.ro = ro
	conn.wo = wo

	return conn, nil
}

func (p *virtioPort) Close() error {
	// port stays open while I/O is pending, even after closing the handle.
	// try to cleanup here to prevent client from getting stuck
	// ERROR_NOT_FOUND is expected (already clean)
	err := syscall.CancelIoEx(p.fd, nil)
	if err != nil && err != syscall.ERROR_NOT_FOUND {
		log.Error("canceling I/O on serial port: %v", err)
	}

	return p.f.Close()
}

// SetWriteDeadline sets the deadline for writes that start after the call.
func (p *virtioPort) SetWriteDeadline(t time.Time) error {
	p.wl.Lock()
	defer p.wl.Unlock()

	p.deadline = t
	return nil
}

// Write writes in pieces, because the virtio serial driver refuses a write of
// 1 MB.
func (p *virtioPort) Write(buf []byte) (int, error) {
	p.wl.Lock()
	defer p.wl.Unlock()

	var sent int
	for sent < len(buf) {
		n, err := p.write(buf[sent:min(len(buf), sent+writePiece)])
		sent += n
		if err != nil {
			return sent, err
		}
	}

	return sent, nil
}

func (p *virtioPort) write(buf []byte) (int, error) {
	if err := resetEvent(p.wo.HEvent); err != nil {
		return 0, err
	}
	var n uint32
	err := syscall.WriteFile(p.fd, buf, &n, p.wo)
	if err != nil && err != syscall.ERROR_IO_PENDING {
		return int(n), err
	}
	return finishWrite(p, p.deadline)
}

func (p *virtioPort) waitWrite(limit time.Duration) (bool, error) {
	event, err := syscall.WaitForSingleObject(p.wo.HEvent, uint32(limit.Milliseconds()))
	return event == syscall.WAIT_OBJECT_0, err
}

func (p *virtioPort) cancelWrite() error {
	// ERROR_NOT_FOUND: the write already finished
	if err := syscall.CancelIoEx(p.fd, p.wo); err != nil && err != syscall.ERROR_NOT_FOUND {
		return err
	}
	return nil
}

func (p *virtioPort) writeResult() (int, error) {
	return getOverlappedResult(p.fd, p.wo)
}

func (p *virtioPort) Read(buf []byte) (int, error) {
	if p == nil || p.f == nil {
		return 0, fmt.Errorf("Invalid port on read %v %v", p, p.f)
	}
	p.rl.Lock()
	defer p.rl.Unlock()
	if err := resetEvent(p.ro.HEvent); err != nil {
		return 0, err
	}
	var done uint32
	err := syscall.ReadFile(p.fd, buf, &done, p.ro)
	if err != nil && err != syscall.ERROR_IO_PENDING {
		return int(done), err
	}
	return getOverlappedResult(p.fd, p.ro)
}

var (
	nGetOverlappedResult,
	nCreateEvent,
	nResetEvent uintptr
)

func init() {
	k32, err := syscall.LoadLibrary("kernel32.dll")
	if err != nil {
		panic("LoadLibrary " + err.Error())
	}
	defer syscall.FreeLibrary(k32)
	nGetOverlappedResult = getProcAddr(k32, "GetOverlappedResult")
	nCreateEvent = getProcAddr(k32, "CreateEventW")
	nResetEvent = getProcAddr(k32, "ResetEvent")
}

func getProcAddr(lib syscall.Handle, name string) uintptr {
	addr, err := syscall.GetProcAddress(lib, name)
	if err != nil {
		panic(name + " " + err.Error())
	}
	return addr
}

func resetEvent(h syscall.Handle) error {
	r, _, err := syscall.Syscall(nResetEvent, 1, uintptr(h), 0, 0)
	if r == 0 {
		return err
	}
	return nil
}

func newOverlapped() (*syscall.Overlapped, error) {
	var overlapped syscall.Overlapped
	r, _, err := syscall.Syscall6(nCreateEvent, 4, 0, 1, 0, 0, 0, 0)
	if r == 0 {
		return nil, err
	}
	overlapped.HEvent = syscall.Handle(r)
	return &overlapped, nil
}

func getOverlappedResult(h syscall.Handle, overlapped *syscall.Overlapped) (int, error) {
	var n int
	r, _, err := syscall.Syscall6(nGetOverlappedResult, 4,
		uintptr(h),
		uintptr(unsafe.Pointer(overlapped)),
		uintptr(unsafe.Pointer(&n)), 1, 0, 0)
	if r == 0 {
		return n, err
	}
	return n, nil
}
